package controller

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acidv1 "github.com/zalando/postgres-operator/v2/pkg/apis/acid.zalan.do/v1"
	fakeacidv1 "github.com/zalando/postgres-operator/v2/pkg/generated/clientset/versioned/fake"
	"github.com/zalando/postgres-operator/v2/pkg/spec"
	"github.com/zalando/postgres-operator/v2/pkg/util"
	"github.com/zalando/postgres-operator/v2/pkg/util/k8sutil"
	"github.com/zalando/postgres-operator/v2/pkg/util/ringlog"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kyaml "k8s.io/apimachinery/pkg/util/yaml"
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

func TestManifestServiceAccountUpdateRBAC(t *testing.T) {
	for _, name := range []string{"operator-service-account-rbac.yaml", "operator-service-account-rbac-openshift.yaml"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", "manifests", name))
			if err != nil {
				t.Fatal(err)
			}
			decoder := kyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
			required := map[string]string{"serviceaccounts": "update"}
			found := make(map[string]bool)
			for {
				var role struct {
					Kind  string
					Rules []rbacv1.PolicyRule
				}
				if err := decoder.Decode(&role); err == io.EOF {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				if role.Kind != "ClusterRole" && role.Kind != "Role" {
					continue
				}
				for _, rule := range role.Rules {
					for _, resource := range rule.Resources {
						verbRequired, needed := required[resource]
						if !needed {
							continue
						}
						for _, verb := range rule.Verbs {
							if verb == verbRequired {
								found[resource] = true
							}
						}
					}
				}
			}
			for resource, verb := range required {
				if !found[resource] {
					t.Fatalf("operator RBAC must allow %s on %s for IRSA reconciliation", verb, resource)
				}
			}
		})
	}
}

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

type startupTestPodInformer struct {
	cache.SharedIndexInformer
	started chan struct{}
	synced  atomic.Bool
}

func (i *startupTestPodInformer) Run(stopCh <-chan struct{}) {
	close(i.started)
	<-stopCh
}

func (i *startupTestPodInformer) HasSynced() bool {
	return i.synced.Load()
}

func TestInitialClusterWorkersWaitForPodInformerSync(t *testing.T) {
	c := newPostgresqlTestControllerWithQueues()
	c.workerLogs = make(map[uint32]ringlog.RingLogger)
	informer := &startupTestPodInformer{started: make(chan struct{})}
	c.podInformer = informer

	for i := 0; i < 2; i++ {
		pg := &acidv1.Postgresql{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("acid-test-%d", i),
				Namespace: "default",
				UID:       types.UID(fmt.Sprintf("uid-%d", i)),
			},
		}
		event := ClusterEvent{EventType: EventDelete, UID: pg.UID, OldSpec: pg}
		if err := c.clusterEventStores[0].Add(event); err != nil {
			t.Fatal(err)
		}
		if err := (*c.clusterEventQueues[0]).Add(event); err != nil {
			t.Fatal(err)
		}
	}

	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	started := make(chan bool, 1)
	go func() {
		started <- c.startPodInformerAndWorkers(stopCh, &wg)
	}()
	defer func() {
		close(stopCh)
		wg.Wait()
	}()

	select {
	case <-informer.started:
	case <-time.After(time.Second):
		t.Fatal("pod informer did not start")
	}
	if got := len(c.clusterEventStores[0].List()); got != 2 {
		t.Fatalf("cluster events were processed before the pod informer synced: %d remain", got)
	}

	informer.synced.Store(true)
	select {
	case ok := <-started:
		if !ok {
			t.Fatal("pod informer synchronization was not completed")
		}
	case <-time.After(time.Second):
		t.Fatal("startup did not continue after the pod informer synced")
	}

	deadline := time.Now().Add(time.Second)
	for len(c.clusterEventStores[0].List()) != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := len(c.clusterEventStores[0].List()); got != 0 {
		t.Fatalf("worker did not process both queued cluster events after informer sync: %d remain", got)
	}
}

func TestSyncedManifestUIDMustMatchEvent(t *testing.T) {
	eventUID := types.UID("event-cluster")
	latest := testPostgresqlOwnedBy("postgresql-test")
	latest.UID = types.UID("recreated-cluster")

	if manifestUIDMatchesEvent(latest, eventUID) {
		t.Fatal("manifestUIDMatchesEvent should reject a recreated cluster")
	}
}

func TestDeletionTimestampFromSpecsUsesLatestManifest(t *testing.T) {
	deletedAt := metav1.NewTime(time.Now())
	cached := testPostgresqlOwnedBy("postgresql-test")
	latest := cached.DeepCopy()
	latest.DeletionTimestamp = &deletedAt

	got := deletionTimestampFromSpecs(*cached, *latest)
	if got == nil || !got.Equal(&deletedAt) {
		t.Fatalf("deletionTimestampFromSpecs() = %v, want %v", got, deletedAt)
	}
}

func TestDeletionTimestampFromSpecsIgnoresOldClusterUID(t *testing.T) {
	deletedAt := metav1.NewTime(time.Now())
	cached := testPostgresqlOwnedBy("postgresql-test")
	cached.UID = types.UID("old-cluster")
	cached.DeletionTimestamp = &deletedAt

	latest := testPostgresqlOwnedBy("postgresql-test")
	latest.UID = types.UID("new-cluster")

	got := deletionTimestampFromSpecs(*cached, *latest)
	if got != nil {
		t.Fatalf("deletionTimestampFromSpecs() reused timestamp across UID change: %v", got)
	}
}

func TestPeriodicRepairQueuesClusterKeyOnly(t *testing.T) {
	c := newPostgresqlTestControllerWithQueues()
	pg := testPostgresqlOwnedBy("postgresql-test")

	c.queueClusterEvent(nil, pg, EventRepair)

	events := c.clusterEventStores[0].List()
	if len(events) != 1 {
		t.Fatalf("repair should queue exactly one event, queued %d", len(events))
	}
	event, ok := events[0].(ClusterEvent)
	if !ok {
		t.Fatalf("queued object is not a ClusterEvent: %T", events[0])
	}
	if event.NewSpec != nil || event.OldSpec != nil {
		t.Errorf("periodic repair should not cache manifests, got old=%+v new=%+v", event.OldSpec, event.NewSpec)
	}
	if event.ClusterName != util.NameFromMeta(pg.ObjectMeta) {
		t.Errorf("repair cluster name = %+v, want %+v", event.ClusterName, util.NameFromMeta(pg.ObjectMeta))
	}
}

func TestPeriodicSyncQueuesClusterKeyOnly(t *testing.T) {
	c := newPostgresqlTestControllerWithQueues()
	pg := testPostgresqlOwnedBy("postgresql-test")

	c.queueClusterEvent(nil, pg, EventSync)

	events := c.clusterEventStores[0].List()
	if len(events) != 1 {
		t.Fatalf("sync should queue exactly one event, queued %d", len(events))
	}
	event, ok := events[0].(ClusterEvent)
	if !ok {
		t.Fatalf("queued object is not a ClusterEvent: %T", events[0])
	}
	if event.NewSpec != nil {
		t.Errorf("periodic sync should not cache the manifest, got %+v", event.NewSpec)
	}
	if event.OldSpec != nil {
		t.Errorf("periodic sync should not cache an old manifest, got %+v", event.OldSpec)
	}
	if event.ClusterName != util.NameFromMeta(pg.ObjectMeta) {
		t.Errorf("sync cluster name = %+v, want %+v", event.ClusterName, util.NameFromMeta(pg.ObjectMeta))
	}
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
	if event.NewSpec != nil {
		t.Errorf("adoption sync should not cache the manifest, got %+v", event.NewSpec)
	}
	if event.ClusterName != util.NameFromMeta(testPostgresqlOwnedBy("postgresql-test").ObjectMeta) {
		t.Errorf("adoption sync should carry the cluster key, got %+v", event.ClusterName)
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

func testPostgresqlVersion(name, resourceVersion string) *acidv1.Postgresql {
	return &acidv1.Postgresql{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: "default", UID: types.UID("uid-" + name), ResourceVersion: resourceVersion}}
}

// popClusterEvent takes the next event like a worker does, or fails if there is none
func popClusterEvent(t *testing.T, c *Controller) ClusterEvent {
	t.Helper()
	if len(c.clusterEventStores[0].List()) == 0 {
		t.Fatal("expected a pending event")
	}
	obj, err := c.clusterEventQueues[0].Pop(func(interface{}, bool) error { return nil })
	if err != nil {
		t.Fatalf("could not pop event: %v", err)
	}
	if err := c.clusterEventStores[0].Delete(obj); err != nil {
		t.Fatalf("could not delete event from the store: %v", err)
	}
	return obj.(ClusterEvent)
}

func TestPendingUpdatesAreCombined(t *testing.T) {
	c := newPostgresqlTestControllerWithQueues()
	update := func(oldVersion, newVersion string) {
		c.queueClusterEvent(testPostgresqlVersion("acid-test", oldVersion), testPostgresqlVersion("acid-test", newVersion), EventUpdate)
	}

	update("1", "2")
	update("2", "3")

	// the worker reads the latest manifest, so only the old spec of the first update matters
	event := popClusterEvent(t, c)
	if event.EventType != EventUpdate || event.OldSpec.ResourceVersion != "1" {
		t.Errorf("expected update based on version 1, got %s based on version %s", event.EventType, event.OldSpec.ResourceVersion)
	}
	if pending := c.clusterEventStores[0].List(); len(pending) != 0 {
		t.Errorf("expected both updates to be combined, still pending: %v", pending)
	}

	// the worker might have read the manifest already, so this one needs an event of its own
	update("3", "4")
	if event := popClusterEvent(t, c); event.OldSpec.ResourceVersion != "3" {
		t.Errorf("expected update based on version 3, got version %s", event.OldSpec.ResourceVersion)
	}
}

func TestDeleteDiscardsPendingEvents(t *testing.T) {
	c := newPostgresqlTestControllerWithQueues()
	c.opConfig.EnableOwnerReferences = util.True() // allows deletion without annotations

	c.queueClusterEvent(testPostgresqlVersion("acid-test", "1"), testPostgresqlVersion("acid-test", "2"), EventUpdate)
	c.queueClusterEvent(nil, testPostgresqlVersion("acid-test", "2"), EventSync)
	c.queueClusterEvent(nil, testPostgresqlVersion("acid-other", "1"), EventSync)
	c.queueClusterEvent(testPostgresqlVersion("acid-test", "2"), nil, EventDelete)

	var got []string
	c.clusterEventQueues[0].Close() // a closed queue still hands out the remaining events
	for {
		obj, err := c.clusterEventQueues[0].Pop(func(interface{}, bool) error { return nil })
		if err != nil {
			break
		}
		event := obj.(ClusterEvent)
		got = append(got, fmt.Sprintf("%s %s", event.EventType, event.ClusterName.Name))
	}
	sort.Strings(got)

	expected := []string{fmt.Sprintf("%s acid-test", EventDelete), fmt.Sprintf("%s acid-other", EventSync)}
	sort.Strings(expected)
	if !reflect.DeepEqual(got, expected) {
		t.Errorf("expected queued events %v, got %v", expected, got)
	}
}

// A worker processing an event must not block queueing, because the informer handler queueing
// the event serves all clusters. On shutdown the events still pending must not be processed.
func TestBusyWorkerDoesNotBlockQueueing(t *testing.T) {
	c := newPostgresqlTestControllerWithQueues()
	processing := make(chan string, 2)
	release := make(chan struct{})
	acidClient := fakeacidv1.NewSimpleClientset()
	acidClient.PrependReactor("get", "postgresqls", func(action k8stesting.Action) (bool, runtime.Object, error) {
		processing <- action.(k8stesting.GetAction).GetName()
		<-release
		return true, nil, errors.New("test: stop processing here")
	})
	c.KubeClient = k8sutil.KubernetesClient{PostgresqlsGetter: acidClient.AcidV1()}

	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go c.processClusterEventsQueue(0, stopCh, &wg)

	c.queueClusterEvent(nil, testPostgresqlVersion("acid-busy", "1"), EventSync)
	select {
	case <-processing:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start processing")
	}

	queued := make(chan struct{})
	go func() {
		c.queueClusterEvent(nil, testPostgresqlVersion("acid-waiting", "1"), EventSync)
		close(queued)
	}()
	select {
	case <-queued:
	case <-time.After(5 * time.Second):
		t.Error("queueing an event is blocked by the busy worker")
	}

	close(stopCh)
	close(release)
	wg.Wait()
	<-queued
	select {
	case name := <-processing:
		t.Errorf("event of %q was processed after shutdown", name)
	default:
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
		{"repair disabled", -time.Second, 10 * time.Minute, 10 * time.Minute, 30 * time.Minute, "", 0},
		{"repair disabled with zero", 0, 10 * time.Minute, 10 * time.Minute, 30 * time.Minute, "", 0},
		{"repair period longer than resync", time.Hour, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute, EventSync, 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newPostgresqlTestControllerWithQueues()
			c.controllerID = "" // own the clusters without a controller annotation
			c.opConfig.ResyncPeriod = &metav1.Duration{Duration: 30 * time.Minute}
			c.opConfig.RepairPeriod = &metav1.Duration{Duration: tt.repairPeriod}
			// the list kind of the CRD is registered as "postgresqlList", which the fake object tracker cannot list
			acidClient := fakeacidv1.NewSimpleClientset()
			acidClient.PrependReactor("list", "postgresqls", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, &acidv1.PostgresqlList{Items: []acidv1.Postgresql{*healthy.DeepCopy(), *failed.DeepCopy()}}, nil
			})
			c.KubeClient = k8sutil.KubernetesClient{PostgresqlsGetter: acidClient.AcidV1()}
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
					t.Errorf("expected %s event, got %s for %s", tt.expectedEvent, e.EventType, e.ClusterName)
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
