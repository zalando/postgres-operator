package controller

import (
	"fmt"
	"reflect"
	"sort"
	"testing"
	"time"

	acidv1 "github.com/zalando/postgres-operator/v2/pkg/apis/acid.zalan.do/v1"
	fakeacidv1 "github.com/zalando/postgres-operator/v2/pkg/generated/clientset/versioned/fake"
	"github.com/zalando/postgres-operator/v2/pkg/spec"
	"github.com/zalando/postgres-operator/v2/pkg/util"
	"github.com/zalando/postgres-operator/v2/pkg/util/k8sutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

var (
	True  = true
	False = false
)

func newPostgresqlTestController() *Controller {
	controller := NewController(&spec.ControllerConfig{}, "postgresql-test")
	return controller
}

var postgresqlTestController = newPostgresqlTestController()

func TestControllerOwnershipOnPostgresql(t *testing.T) {
	tests := []struct {
		name  string
		pg    *acidv1.Postgresql
		owned bool
		error string
	}{
		{
			"Postgres cluster with defined ownership of mocked controller",
			&acidv1.Postgresql{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{"acid.zalan.do/controller": "postgresql-test"},
				},
			},
			True,
			"Postgres cluster should be owned by operator, but controller says no",
		},
		{
			"Postgres cluster with defined ownership of another controller",
			&acidv1.Postgresql{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{"acid.zalan.do/controller": "stups-test"},
				},
			},
			False,
			"Postgres cluster should be owned by another operator, but controller say yes",
		},
		{
			"Test Postgres cluster without defined ownership",
			&acidv1.Postgresql{},
			False,
			"Postgres cluster should be owned by operator with empty controller ID, but controller says yes",
		},
	}
	for _, tt := range tests {
		if postgresqlTestController.hasOwnership(tt.pg) != tt.owned {
			t.Errorf("%s: %v", tt.name, tt.error)
		}
	}
}

func TestMeetsClusterDeleteAnnotations(t *testing.T) {
	// set delete annotations in configuration
	postgresqlTestController.opConfig.DeleteAnnotationDateKey = "delete-date"
	postgresqlTestController.opConfig.DeleteAnnotationNameKey = "delete-clustername"

	currentTime := time.Now()
	today := currentTime.Format("2006-01-02") // go's reference date
	clusterName := "acid-test-cluster"

	tests := []struct {
		name  string
		pg    *acidv1.Postgresql
		error string
	}{
		{
			"Postgres cluster with matching delete annotations",
			&acidv1.Postgresql{
				ObjectMeta: metav1.ObjectMeta{
					Name: clusterName,
					Annotations: map[string]string{
						"delete-date":        today,
						"delete-clustername": clusterName,
					},
				},
			},
			"",
		},
		{
			"Postgres cluster with violated delete date annotation",
			&acidv1.Postgresql{
				ObjectMeta: metav1.ObjectMeta{
					Name: clusterName,
					Annotations: map[string]string{
						"delete-date":        "2020-02-02",
						"delete-clustername": clusterName,
					},
				},
			},
			fmt.Sprintf("annotation delete-date not matching the current date: got 2020-02-02, expected %s", today),
		},
		{
			"Postgres cluster with violated delete cluster name annotation",
			&acidv1.Postgresql{
				ObjectMeta: metav1.ObjectMeta{
					Name: clusterName,
					Annotations: map[string]string{
						"delete-date":        today,
						"delete-clustername": "acid-minimal-cluster",
					},
				},
			},
			fmt.Sprintf("annotation delete-clustername not matching the cluster name: got acid-minimal-cluster, expected %s", clusterName),
		},
		{
			"Postgres cluster with missing delete annotations",
			&acidv1.Postgresql{
				ObjectMeta: metav1.ObjectMeta{
					Name:        clusterName,
					Annotations: map[string]string{},
				},
			},
			"annotation delete-date not set in manifest to allow cluster deletion",
		},
		{
			"Postgres cluster with missing delete cluster name annotation",
			&acidv1.Postgresql{
				ObjectMeta: metav1.ObjectMeta{
					Name: clusterName,
					Annotations: map[string]string{
						"delete-date": today,
					},
				},
			},
			"annotation delete-clustername not set in manifest to allow cluster deletion",
		},
	}
	for _, tt := range tests {
		if err := postgresqlTestController.meetsClusterDeleteAnnotations(tt.pg); err != nil {
			if !reflect.DeepEqual(err.Error(), tt.error) {
				t.Errorf("Expected error %q, got: %v", tt.error, err)
			}
		}
	}
}

// newPostgresqlTestControllerWithQueues builds a controller with just enough of the
// event machinery for queueClusterEvent to run. The real operator sets these up in
// initController, which also reads infrastructure roles and starts the API server.
func newPostgresqlTestControllerWithQueues() *Controller {
	c := NewController(&spec.ControllerConfig{}, "postgresql-test")
	c.opConfig.Workers = 1
	keyFn := func(obj interface{}) (string, error) {
		e, ok := obj.(ClusterEvent)
		if !ok {
			return "", fmt.Errorf("could not cast to cluster event")
		}
		return queueClusterKey(e.EventType, e.UID), nil
	}
	c.clusterEventStores = []cache.Store{cache.NewStore(keyFn)}
	c.clusterEventQueues = []*cache.FIFO{cache.NewFIFO(keyFn)}
	return c
}

func testPostgresqlOwnedBy(controller string) *acidv1.Postgresql {
	return &acidv1.Postgresql{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "acid-test",
			Namespace:   "default",
			UID:         "00000000-0000-0000-0000-000000000001",
			Annotations: map[string]string{"acid.zalan.do/controller": controller},
		},
	}
}

func TestInitialAddEventTypeDetectsStartupChanges(t *testing.T) {
	current := testPostgresqlOwnedBy("postgresql-test")

	unchanged := current.DeepCopy()
	unchanged.ResourceVersion = "2"
	unchanged.Status.PostgresClusterStatus = acidv1.ClusterStatusRunning

	specChanged := current.DeepCopy()
	specChanged.Spec.NumberOfInstances = 3

	annotationsChanged := current.DeepCopy()
	annotationsChanged.Annotations["example.com/changed"] = "true"

	deletionStarted := current.DeepCopy()
	deletionStarted.DeletionTimestamp = &metav1.Time{Time: time.Now()}

	tests := []struct {
		name   string
		added  *acidv1.Postgresql
		expect EventType
	}{
		{name: "unchanged cluster", added: unchanged},
		{name: "spec changed during startup", added: specChanged, expect: EventUpdate},
		{name: "annotations changed during startup", added: annotationsChanged, expect: EventUpdate},
		{name: "deletion started during startup", added: deletionStarted, expect: EventUpdate},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := initialAddEventType(current, tt.added); got != tt.expect {
				t.Errorf("initialAddEventType() = %q, want %q", got, tt.expect)
			}
		})
	}
}

// Changing the controller annotation to this operator's ID makes postgresqlCheck reject
// the previous manifest, so without an explicit branch the event is dropped entirely and
// the cluster is only picked up by the next resync.
func TestPostgresqlUpdateQueuesSyncWhenClusterIsAdopted(t *testing.T) {
	c := newPostgresqlTestControllerWithQueues()

	c.postgresqlUpdate(testPostgresqlOwnedBy("another-operator"), testPostgresqlOwnedBy("postgresql-test"))

	events := c.clusterEventStores[0].List()
	if len(events) != 1 {
		t.Fatalf("adopting a cluster should queue exactly one event, queued %d", len(events))
	}
	event, ok := events[0].(ClusterEvent)
	if !ok {
		t.Fatalf("queued object is not a ClusterEvent: %T", events[0])
	}
	if event.EventType != EventSync {
		t.Errorf("adoption should queue %q, queued %q", EventSync, event.EventType)
	}
	if event.OldSpec != nil {
		t.Errorf("there is no trustworthy old spec on adoption, got %+v", event.OldSpec)
	}
	if event.NewSpec == nil || event.NewSpec.Name != "acid-test" {
		t.Errorf("the new spec should be the adopted cluster, got %+v", event.NewSpec)
	}
}

// An ordinary edit to a cluster this operator already owns must still queue an update.
func TestPostgresqlUpdateStillQueuesUpdateForOwnedCluster(t *testing.T) {
	c := newPostgresqlTestControllerWithQueues()

	owned := testPostgresqlOwnedBy("postgresql-test")
	edited := testPostgresqlOwnedBy("postgresql-test")
	edited.Spec.NumberOfInstances = 3

	c.postgresqlUpdate(owned, edited)

	events := c.clusterEventStores[0].List()
	if len(events) != 1 {
		t.Fatalf("editing an owned cluster should queue exactly one event, queued %d", len(events))
	}
	event := events[0].(ClusterEvent)
	if event.EventType != EventUpdate {
		t.Errorf("an owned edit should queue %q, queued %q", EventUpdate, event.EventType)
	}
	if event.OldSpec == nil {
		t.Error("an owned edit has a usable old spec and should carry it")
	}
}

// Losing ownership is deliberately left alone: stopping management is a different
// decision from starting it, and this operator cannot know the new owner is ready.
func TestPostgresqlUpdateQueuesNothingWhenOwnershipIsLost(t *testing.T) {
	c := newPostgresqlTestControllerWithQueues()

	c.postgresqlUpdate(testPostgresqlOwnedBy("postgresql-test"), testPostgresqlOwnedBy("another-operator"))

	if events := c.clusterEventStores[0].List(); len(events) != 0 {
		t.Errorf("losing ownership should queue nothing, queued %d", len(events))
	}
}

func TestQueueClusterEvents(t *testing.T) {
	c := NewController(&spec.ControllerConfig{}, "queue-test")
	c.opConfig.Workers = 1
	c.opConfig.EnableOwnerReferences = util.True() // allows deletion without annotations
	c.clusterEventStores = []cache.Store{cache.NewStore(clusterEventKeyFunc)}
	c.clusterEventQueues = []*cache.FIFO{cache.NewFIFO(clusterEventKeyFunc)}

	pgWithVersion := func(resourceVersion string) *acidv1.Postgresql {
		return &acidv1.Postgresql{ObjectMeta: metav1.ObjectMeta{
			Name: "acid-test", Namespace: "default", UID: "uid-1", ResourceVersion: resourceVersion}}
	}
	sorted := func(types []EventType) []EventType {
		sort.Slice(types, func(i, j int) bool { return types[i] < types[j] })
		return types
	}
	stored := func() []EventType {
		var types []EventType
		for _, obj := range c.clusterEventStores[0].List() {
			types = append(types, obj.(ClusterEvent).EventType)
		}
		return sorted(types)
	}
	// a closed queue still hands out the remaining events
	drainQueue := func() []EventType {
		var types []EventType
		c.clusterEventQueues[0].Close()
		for {
			obj, err := c.clusterEventQueues[0].Pop(func(interface{}, bool) error { return nil })
			if err != nil {
				return sorted(types)
			}
			types = append(types, obj.(ClusterEvent).EventType)
		}
	}

	// updates are not merged, because each one is applied based on its own old and new spec
	c.queueClusterEvent(pgWithVersion("1"), pgWithVersion("2"), EventUpdate)
	c.queueClusterEvent(pgWithVersion("2"), pgWithVersion("3"), EventUpdate)
	// syncs replace each other
	c.queueClusterEvent(nil, pgWithVersion("3"), EventSync)
	c.queueClusterEvent(nil, pgWithVersion("3"), EventSync)

	expected := []EventType{EventSync, EventUpdate, EventUpdate}
	if got := stored(); !reflect.DeepEqual(got, expected) {
		t.Fatalf("expected pending events %v, got %v", expected, got)
	}

	// a delete discards all pending events of the cluster
	c.queueClusterEvent(pgWithVersion("3"), nil, EventDelete)

	expected = []EventType{EventDelete}
	if got := stored(); !reflect.DeepEqual(got, expected) {
		t.Fatalf("expected pending events %v after delete, got %v", expected, got)
	}
	if got := drainQueue(); !reflect.DeepEqual(got, expected) {
		t.Fatalf("expected queued events %v after delete, got %v", expected, got)
	}
}

func TestClusterListAndSync(t *testing.T) {
	healthy := acidv1.Postgresql{ObjectMeta: metav1.ObjectMeta{Name: "acid-healthy", Namespace: "default", UID: "uid-healthy"},
		Status: acidv1.PostgresStatus{PostgresClusterStatus: acidv1.ClusterStatusRunning}}
	failed := acidv1.Postgresql{ObjectMeta: metav1.ObjectMeta{Name: "acid-failed", Namespace: "default", UID: "uid-failed"},
		Status: acidv1.PostgresStatus{PostgresClusterStatus: acidv1.ClusterStatusUpdateFailed}}
	now := time.Now()

	tests := []struct {
		name          string
		repairPeriod  time.Duration
		sinceSync     time.Duration
		sinceRepair   time.Duration
		expectedTick  time.Duration
		expectedEvent EventType
		expectedCount int
	}{
		{"sync due", 5 * time.Minute, 30 * time.Minute, 5 * time.Minute, 5 * time.Minute, EventSync, 2},
		{"sync due with tick arriving early", 5 * time.Minute, 30*time.Minute - time.Second, 5 * time.Minute, 5 * time.Minute, EventSync, 2},
		{"repair due between syncs", 5 * time.Minute, 10 * time.Minute, 5 * time.Minute, 5 * time.Minute, EventRepair, 1},
		{"repair due with tick arriving early", 5 * time.Minute, 10 * time.Minute, 5*time.Minute - time.Second, 5 * time.Minute, EventRepair, 1},
		{"nothing due", 5 * time.Minute, 2 * time.Minute, 2 * time.Minute, 5 * time.Minute, "", 0},
		{"repair disabled", 0, 10 * time.Minute, 10 * time.Minute, 30 * time.Minute, "", 0},
		{"repair period longer than resync", time.Hour, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute, EventSync, 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewController(&spec.ControllerConfig{}, "")
			c.opConfig.Workers = 1
			c.opConfig.ResyncPeriod = &metav1.Duration{Duration: 30 * time.Minute}
			c.opConfig.RepairPeriod = &metav1.Duration{Duration: tt.repairPeriod}
			// the list kind of the CRD is registered as "postgresqlList", which the fake object tracker cannot list
			acidClient := fakeacidv1.NewSimpleClientset()
			acidClient.PrependReactor("list", "postgresqls", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, &acidv1.PostgresqlList{Items: []acidv1.Postgresql{*healthy.DeepCopy(), *failed.DeepCopy()}}, nil
			})
			c.KubeClient = k8sutil.KubernetesClient{PostgresqlsGetter: acidClient.AcidV1()}
			c.clusterEventStores = []cache.Store{cache.NewStore(clusterEventKeyFunc)}
			c.clusterEventQueues = []*cache.FIFO{cache.NewFIFO(clusterEventKeyFunc)}
			c.lastClusterSyncTime = now.Add(-tt.sinceSync).Unix()
			c.lastClusterRepairTime = now.Add(-tt.sinceRepair).Unix()

			if tick := c.resyncTickPeriod(); tick != tt.expectedTick {
				t.Errorf("expected tick period %v, got %v", tt.expectedTick, tick)
			}
			if err := c.clusterListAndSync(now); err != nil {
				t.Fatalf("clusterListAndSync failed: %v", err)
			}

			queued := c.clusterEventStores[0].List()
			if len(queued) != tt.expectedCount {
				t.Fatalf("expected %d queued events, got %d", tt.expectedCount, len(queued))
			}
			for _, obj := range queued {
				if e := obj.(ClusterEvent); e.EventType != tt.expectedEvent {
					t.Errorf("expected %s event, got %s for %s", tt.expectedEvent, e.EventType, e.NewSpec.Name)
				}
			}
			// the time of the tick is recorded, not the time when queueing finished
			if tt.expectedEvent == EventSync && c.lastClusterSyncTime != now.Unix() {
				t.Errorf("expected last sync time %d, got %d", now.Unix(), c.lastClusterSyncTime)
			}
			if tt.expectedEvent != "" && c.lastClusterRepairTime != now.Unix() {
				t.Errorf("expected last repair time %d, got %d", now.Unix(), c.lastClusterRepairTime)
			}
		})
	}
}
