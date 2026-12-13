package cluster

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/zalando/postgres-operator/v2/mocks"
	acidv1 "github.com/zalando/postgres-operator/v2/pkg/apis/acid.zalan.do/v1"
	"github.com/zalando/postgres-operator/v2/pkg/spec"
	"github.com/zalando/postgres-operator/v2/pkg/util/config"
	"github.com/zalando/postgres-operator/v2/pkg/util/k8sutil"
	"github.com/zalando/postgres-operator/v2/pkg/util/patroni"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
)

func TestDeletePodsWithoutDeleteEvents(t *testing.T) {
	pods := []runtime.Object{
		&v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "acid-test-cluster-0", Namespace: "default", Labels: map[string]string{"application": "spilo", "cluster-name": "acid-test-cluster"}}},
		&v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "acid-test-cluster-1", Namespace: "default", Labels: map[string]string{"application": "spilo", "cluster-name": "acid-test-cluster"}}},
	}
	client := k8sfake.NewSimpleClientset(pods...)
	opConfig := config.Config{}
	opConfig.PodDeletionWaitTimeout = &metav1.Duration{Duration: time.Second}
	opConfig.ResourceCheckInterval = &metav1.Duration{Duration: time.Millisecond}
	opConfig.ClusterNameLabel = "cluster-name"
	opConfig.ClusterLabels = map[string]string{"application": "spilo"}
	c := New(Config{OpConfig: opConfig}, k8sutil.KubernetesClient{PodsGetter: client.CoreV1()},
		acidv1.Postgresql{ObjectMeta: metav1.ObjectMeta{Name: "acid-test-cluster", Namespace: "default"}}, logger, record.NewFakeRecorder(2))

	if err := c.deletePods(); err != nil {
		t.Fatal(err)
	}
	remaining, err := client.CoreV1().Pods("default").List(context.TODO(), metav1.ListOptions{})
	if err != nil || len(remaining.Items) != 0 {
		t.Fatalf("expected both pods to be deleted without events, remaining: %v, error: %v", remaining, err)
	}
}

func TestDeletePodWaitsForDeletion(t *testing.T) {
	podName := spec.NamespacedName{Namespace: "default", Name: "acid-test-cluster-0"}
	for _, tt := range []struct {
		name        string
		deleteError error
		getError    error
		present     bool
		delayed     bool
		shortWait   bool
		wantError   bool
	}{
		{name: "already deleted"},
		{name: "eventual deletion", present: true, delayed: true},
		{name: "timeout shorter than interval", present: true, shortWait: true},
		{name: "waiting times out", present: true, wantError: true},
		{name: "delete fails", present: true, deleteError: fmt.Errorf("delete failed"), wantError: true},
		{name: "read fails", present: true, getError: fmt.Errorf("read failed"), wantError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := k8sfake.NewSimpleClientset()
			if tt.present {
				if _, err := client.CoreV1().Pods(podName.Namespace).Create(context.TODO(),
					&v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podName.Name, Namespace: podName.Namespace}}, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
				if !tt.shortWait {
					client.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, tt.deleteError
					})
				}
			}
			if tt.getError != nil {
				client.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, tt.getError
				})
			}
			if tt.delayed {
				reads := 0
				client.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
					reads++
					if reads > 1 {
						return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, podName.Name)
					}
					return false, nil, nil
				})
			}
			opConfig := config.Config{}
			opConfig.PodDeletionWaitTimeout = &metav1.Duration{Duration: 20 * time.Millisecond}
			opConfig.ResourceCheckInterval = &metav1.Duration{Duration: time.Millisecond}
			if tt.shortWait {
				opConfig.ResourceCheckInterval.Duration = time.Second
			}
			c := New(Config{OpConfig: opConfig}, k8sutil.KubernetesClient{PodsGetter: client.CoreV1()},
				acidv1.Postgresql{ObjectMeta: metav1.ObjectMeta{Name: "acid-test-cluster", Namespace: podName.Namespace}}, logger, record.NewFakeRecorder(2))
			err := c.deletePod(podName)
			if (err != nil) != tt.wantError {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestMigrateSingleMasterPod(t *testing.T) {
	for _, tt := range []struct {
		name          string
		newNode       string
		deleteError   error
		expectedError string
	}{
		{name: "relocated without switchover", newNode: "new-node"},
		{name: "deletion fails", deleteError: fmt.Errorf("delete failed"), expectedError: "delete failed"},
		{name: "pod remains on old node", newNode: "old-node", expectedError: "remained on the same node"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			podName := spec.NamespacedName{Namespace: "default", Name: "acid-test-cluster-0"}
			oldPod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podName.Name, Namespace: podName.Namespace, UID: "old", Labels: map[string]string{"spilo-role": "master"}},
				Spec:       v1.PodSpec{NodeName: "old-node"},
				Status:     v1.PodStatus{PodIP: "192.0.2.1"},
			}
			newPod := oldPod.DeepCopy()
			newPod.UID = "new"
			newPod.Spec.NodeName = tt.newNode
			newPod.Status.PodIP = "192.0.2.2"
			client := k8sfake.NewSimpleClientset(oldPod,
				&v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "old-node"}, Spec: v1.NodeSpec{Unschedulable: true}},
				&v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "new-node"}},
			)
			opConfig := config.Config{}
			opConfig.PodRoleLabel = "spilo-role"
			opConfig.PodDeletionWaitTimeout = &metav1.Duration{Duration: time.Second}
			opConfig.PodLabelWaitTimeout = &metav1.Duration{Duration: time.Second}
			opConfig.ResourceCheckInterval = &metav1.Duration{Duration: time.Millisecond}
			c := New(Config{OpConfig: opConfig}, k8sutil.KubernetesClient{PodsGetter: client.CoreV1(), NodesGetter: client.CoreV1()},
				acidv1.Postgresql{ObjectMeta: metav1.ObjectMeta{Name: "acid-test-cluster", Namespace: podName.Namespace}}, logger, record.NewFakeRecorder(2))
			replicas := int32(1)
			c.Statefulset = &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Replicas: &replicas}}
			// A single-member cluster must not make any Patroni switchover request,
			// especially to the IP of the deleted pod.
			c.patroni = patroni.New(patroniLogger, mocks.NewMockHTTPClient(gomock.NewController(t)))
			deletions := 0
			client.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				deletions++
				if tt.deleteError != nil {
					return true, nil, tt.deleteError
				}
				if err := client.Tracker().Delete(v1.SchemeGroupVersion.WithResource("pods"), podName.Namespace, podName.Name); err != nil {
					return true, nil, err
				}
				if err := client.Tracker().Create(v1.SchemeGroupVersion.WithResource("pods"), newPod, podName.Namespace); err != nil {
					return true, nil, err
				}
				return true, nil, nil
			})
			err := c.MigrateMasterPod(podName)
			if tt.expectedError == "" {
				if err != nil {
					t.Fatalf("migration failed: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.expectedError) {
				t.Fatalf("expected error containing %q, got %v", tt.expectedError, err)
			}
			if deletions != 1 {
				t.Fatalf("expected one pod recreation, got %d deletions", deletions)
			}
		})
	}
}

func TestRecreatePodWithoutEvents(t *testing.T) {
	podName := spec.NamespacedName{Namespace: "default", Name: "acid-test-cluster-0"}
	oldPod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: podName.Name, Namespace: podName.Namespace, UID: "old",
		Labels: map[string]string{"spilo-role": "master"},
	}}
	newPod := oldPod.DeepCopy()
	newPod.UID = "new"
	delete(newPod.Labels, "spilo-role")
	client := k8sfake.NewSimpleClientset(oldPod)
	opConfig := config.Config{}
	opConfig.PodRoleLabel = "spilo-role"
	opConfig.ResourceCheckInterval = &metav1.Duration{Duration: time.Millisecond}
	opConfig.PodDeletionWaitTimeout = &metav1.Duration{Duration: time.Second}
	opConfig.PodLabelWaitTimeout = &metav1.Duration{Duration: time.Second}
	c := New(Config{OpConfig: opConfig}, k8sutil.KubernetesClient{PodsGetter: client.CoreV1()},
		acidv1.Postgresql{}, logger, record.NewFakeRecorder(2))
	gets := 0
	client.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		gets++
		switch gets {
		case 1, 2:
			return true, oldPod.DeepCopy(), nil
		case 3, 4:
			return true, newPod.DeepCopy(), nil
		default:
			labeled := newPod.DeepCopy()
			labeled.Labels["spilo-role"] = "replica"
			return true, labeled, nil
		}
	})
	pod, err := c.recreatePod(podName)
	if err != nil {
		t.Fatalf("recreation failed: %v", err)
	}
	if pod.UID != "new" || pod.Labels["spilo-role"] != "replica" || gets < 5 {
		t.Fatalf("returned wrong pod after %d reads: %#v", gets, pod)
	}
	for _, action := range client.Actions() {
		if action.GetVerb() == "delete" {
			options := action.(k8stesting.DeleteAction).GetDeleteOptions()
			if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != oldPod.UID {
				t.Fatalf("delete did not require the original UID: %#v", options)
			}
			if options.PropagationPolicy == nil || *options.PropagationPolicy != metav1.DeletePropagationOrphan {
				t.Fatalf("delete did not preserve the propagation policy: %#v", options)
			}
			return
		}
	}
	t.Fatal("expected a pod delete")
}

func TestRecreatePodDoesNotDeleteConcurrentReplacement(t *testing.T) {
	podName := spec.NamespacedName{Namespace: "default", Name: "acid-test-cluster-0"}
	oldPod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podName.Name, Namespace: podName.Namespace, UID: "old"}}
	replacement := oldPod.DeepCopy()
	replacement.UID = "new"
	client := k8sfake.NewSimpleClientset(oldPod)
	opConfig := config.Config{}
	opConfig.ResourceCheckInterval = &metav1.Duration{Duration: time.Millisecond}
	opConfig.PodDeletionWaitTimeout = &metav1.Duration{Duration: 20 * time.Millisecond}
	opConfig.PodLabelWaitTimeout = &metav1.Duration{Duration: 20 * time.Millisecond}
	c := New(Config{OpConfig: opConfig}, k8sutil.KubernetesClient{PodsGetter: client.CoreV1()},
		acidv1.Postgresql{}, logger, record.NewFakeRecorder(2))

	client.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		resource := v1.SchemeGroupVersion.WithResource("pods")
		if err := client.Tracker().Delete(resource, podName.Namespace, podName.Name); err != nil {
			t.Fatal(err)
		}
		if err := client.Tracker().Create(resource, replacement, podName.Namespace); err != nil {
			t.Fatal(err)
		}
		options := action.(k8stesting.DeleteAction).GetDeleteOptions()
		if options.Preconditions != nil && options.Preconditions.UID != nil && *options.Preconditions.UID != replacement.UID {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, podName.Name, fmt.Errorf("UID precondition failed"))
		}
		return false, nil, nil
	})

	if _, err := c.recreatePod(podName); !apierrors.IsConflict(err) {
		t.Fatalf("expected a UID precondition conflict, got %v", err)
	}
	pod, err := client.CoreV1().Pods(podName.Namespace).Get(context.TODO(), podName.Name, metav1.GetOptions{})
	if err != nil || pod.UID != replacement.UID {
		t.Fatalf("replacement was not preserved: pod=%v, error=%v", pod, err)
	}
}

func TestRecreatePodWaitTimeouts(t *testing.T) {
	for _, tt := range []struct {
		name        string
		replacement bool
		wantError   string
	}{
		{name: "old pod remains", wantError: "pod deletion wait failed"},
		{name: "replacement has no role", replacement: true, wantError: "pod label wait failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			podName := spec.NamespacedName{Namespace: "default", Name: "acid-test-cluster-0"}
			oldPod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: podName.Name, Namespace: podName.Namespace, UID: "old",
				Labels: map[string]string{"spilo-role": "master"},
			}}
			client := k8sfake.NewSimpleClientset(oldPod)
			opConfig := config.Config{}
			opConfig.PodRoleLabel = "spilo-role"
			opConfig.ResourceCheckInterval = &metav1.Duration{Duration: time.Millisecond}
			opConfig.PodDeletionWaitTimeout = &metav1.Duration{Duration: 20 * time.Millisecond}
			opConfig.PodLabelWaitTimeout = &metav1.Duration{Duration: 20 * time.Millisecond}
			c := New(Config{OpConfig: opConfig}, k8sutil.KubernetesClient{PodsGetter: client.CoreV1()},
				acidv1.Postgresql{}, logger, record.NewFakeRecorder(2))
			deleted := false
			client.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				deleted = true
				return true, nil, nil
			})
			client.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				pod := oldPod.DeepCopy()
				if deleted && tt.replacement {
					pod.UID = "new"
					delete(pod.Labels, "spilo-role")
				}
				return true, pod, nil
			})
			if _, err := c.recreatePod(podName); err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("expected %q, got %v", tt.wantError, err)
			}
		})
	}
}

func TestMigrateMasterPodWithReplica(t *testing.T) {
	podName := spec.NamespacedName{Namespace: "default", Name: "acid-test-cluster-0"}
	master := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: podName.Name, Namespace: podName.Namespace, Labels: map[string]string{"spilo-role": "master"}},
		Spec:       v1.PodSpec{NodeName: "old-node"},
		Status:     v1.PodStatus{PodIP: "192.0.2.1"},
	}
	replica := master.DeepCopy()
	replica.Name = "acid-test-cluster-1"
	replica.Labels["spilo-role"] = "replica"
	replica.Spec.NodeName = "new-node"
	replica.Status.PodIP = "192.0.2.2"
	client := k8sfake.NewSimpleClientset(master, replica,
		&v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "old-node"}, Spec: v1.NodeSpec{Unschedulable: true}},
		&v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "new-node"}},
	)
	opConfig := config.Config{}
	opConfig.PodRoleLabel = "spilo-role"
	opConfig.PodLabelWaitTimeout = &metav1.Duration{Duration: time.Second}
	opConfig.ResourceCheckInterval = &metav1.Duration{Duration: time.Millisecond}
	opConfig.PatroniAPICheckInterval = &metav1.Duration{Duration: time.Millisecond}
	opConfig.PatroniAPICheckTimeout = &metav1.Duration{Duration: time.Second}
	c := New(Config{OpConfig: opConfig}, k8sutil.KubernetesClient{PodsGetter: client.CoreV1(), NodesGetter: client.CoreV1()},
		acidv1.Postgresql{ObjectMeta: metav1.ObjectMeta{Name: "acid-test-cluster", Namespace: podName.Namespace}}, logger, record.NewFakeRecorder(2))
	replicas := int32(2)
	c.Statefulset = &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Replicas: &replicas}}
	mockClient := mocks.NewMockHTTPClient(gomock.NewController(t))
	c.patroni = patroni.New(patroniLogger, mockClient)
	mockClient.EXPECT().Get("http://192.0.2.1:8008/patroni").Return(&http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"patroni":{"version":"4.1.0"}}`)),
	}, nil)
	mockClient.EXPECT().Get("http://192.0.2.1:8008/cluster").Return(&http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"members":[{"name":"acid-test-cluster-1","role":"replica","state":"streaming","lag":0}]}`)),
	}, nil)
	mockClient.EXPECT().Do(gomock.Any()).DoAndReturn(func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		if req.Method != http.MethodPost || req.URL.String() != "http://192.0.2.1:8008/switchover" || !strings.Contains(string(body), `"member":"acid-test-cluster-1"`) {
			t.Fatalf("unexpected switchover: %s %s %s", req.Method, req.URL, body)
		}
		promoted := replica.DeepCopy()
		promoted.Labels["spilo-role"] = "master"
		if err := client.Tracker().Update(v1.SchemeGroupVersion.WithResource("pods"), promoted, replica.Namespace); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	if err := c.MigrateMasterPod(podName); err != nil {
		t.Fatalf("migration failed: %v", err)
	}
	for _, action := range client.Actions() {
		if action.GetVerb() == "delete" {
			t.Fatal("a healthy replica must not be recreated")
		}
	}
}

func TestSwitchoverConfirmsCurrentMaster(t *testing.T) {
	for _, tt := range []struct {
		name      string
		promote   bool
		scheduled bool
		wantError string
	}{
		{name: "promotion occurs before response", promote: true},
		{name: "candidate remains replica", wantError: `last role "replica"`},
		{name: "scheduled switchover does not wait", scheduled: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			master := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "acid-test-cluster-0", Namespace: "default"},
				Status:     v1.PodStatus{PodIP: "192.0.2.1"},
			}
			replica := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "acid-test-cluster-1", Namespace: "default", Labels: map[string]string{"spilo-role": "replica"},
			}}
			candidate := spec.NamespacedName{Namespace: replica.Namespace, Name: replica.Name}
			client := k8sfake.NewSimpleClientset(replica)
			opConfig := config.Config{}
			opConfig.PodRoleLabel = "spilo-role"
			opConfig.ResourceCheckInterval = &metav1.Duration{Duration: time.Millisecond}
			opConfig.PodLabelWaitTimeout = &metav1.Duration{Duration: 30 * time.Millisecond}
			c := New(Config{OpConfig: opConfig}, k8sutil.KubernetesClient{PodsGetter: client.CoreV1()},
				acidv1.Postgresql{}, logger, record.NewFakeRecorder(10))
			mockClient := mocks.NewMockHTTPClient(gomock.NewController(t))
			c.patroni = patroni.New(patroniLogger, mockClient)
			mockClient.EXPECT().Do(gomock.Any()).DoAndReturn(func(*http.Request) (*http.Response, error) {
				if tt.promote {
					promoted := replica.DeepCopy()
					promoted.Labels["spilo-role"] = "master"
					if err := client.Tracker().Update(v1.SchemeGroupVersion.WithResource("pods"), promoted, replica.Namespace); err != nil {
						t.Fatal(err)
					}
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
			})
			err := c.Switchover(master, candidate, tt.scheduled)
			if tt.wantError == "" && err != nil {
				t.Fatalf("switchover failed: %v", err)
			}
			if tt.wantError != "" && (err == nil || !strings.Contains(err.Error(), tt.wantError)) {
				t.Fatalf("expected error containing %q, got %v", tt.wantError, err)
			}
			if tt.scheduled && len(client.Actions()) != 0 {
				t.Fatalf("scheduled switchover unexpectedly checked pod state: %v", client.Actions())
			}
		})
	}
}

func TestGetSwitchoverCandidate(t *testing.T) {
	testName := "test getting right switchover candidate"
	namespace := "default"

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	var cluster = New(
		Config{
			OpConfig: config.Config{
				PatroniAPICheckInterval: &metav1.Duration{Duration: 1 * time.Second},
				PatroniAPICheckTimeout:  &metav1.Duration{Duration: 5 * time.Second},
			},
		}, k8sutil.KubernetesClient{}, acidv1.Postgresql{}, logger, eventRecorder)

	// simulate different member scenarios
	tests := []struct {
		subtest           string
		clusterJson       string
		patroniVersion    string
		syncModeEnabled   bool
		expectedCandidate spec.NamespacedName
		expectedError     error
	}{
		{
			subtest:           "choose sync_standby over replica",
			clusterJson:       `{"members": [{"name": "acid-test-cluster-0", "role": "leader", "state": "running", "api_url": "http://192.168.100.1:8008/patroni", "host": "192.168.100.1", "port": 5432, "timeline": 1}, {"name": "acid-test-cluster-1", "role": "sync_standby", "state": "streaming", "api_url": "http://192.168.100.2:8008/patroni", "host": "192.168.100.2", "port": 5432, "timeline": 1, "lag": 0}, {"name": "acid-test-cluster-2", "role": "replica", "state": "streaming", "api_url": "http://192.168.100.3:8008/patroni", "host": "192.168.100.3", "port": 5432, "timeline": 1, "lag": 0}]}`,
			syncModeEnabled:   true,
			expectedCandidate: spec.NamespacedName{Namespace: namespace, Name: "acid-test-cluster-1"},
			expectedError:     nil,
		},
		{
			subtest:           "no running sync_standby available",
			clusterJson:       `{"members": [{"name": "acid-test-cluster-0", "role": "leader", "state": "running", "api_url": "http://192.168.100.1:8008/patroni", "host": "192.168.100.1", "port": 5432, "timeline": 1}, {"name": "acid-test-cluster-1", "role": "replica", "state": "streaming", "api_url": "http://192.168.100.2:8008/patroni", "host": "192.168.100.2", "port": 5432, "timeline": 1, "lag": 0}]}`,
			syncModeEnabled:   true,
			expectedCandidate: spec.NamespacedName{},
			expectedError:     fmt.Errorf("failed to get Patroni cluster members: unexpected end of JSON input"),
		},
		{
			subtest:           "choose replica with lowest lag",
			clusterJson:       `{"members": [{"name": "acid-test-cluster-0", "role": "leader", "state": "running", "api_url": "http://192.168.100.1:8008/patroni", "host": "192.168.100.1", "port": 5432, "timeline": 1}, {"name": "acid-test-cluster-1", "role": "replica", "state": "streaming", "api_url": "http://192.168.100.2:8008/patroni", "host": "192.168.100.2", "port": 5432, "timeline": 1, "lag": 5}, {"name": "acid-test-cluster-2", "role": "replica", "state": "streaming", "api_url": "http://192.168.100.3:8008/patroni", "host": "192.168.100.3", "port": 5432, "timeline": 1, "lag": 2}]}`,
			syncModeEnabled:   false,
			expectedCandidate: spec.NamespacedName{Namespace: namespace, Name: "acid-test-cluster-2"},
			expectedError:     nil,
		},
		{
			subtest:           "choose replica with lowest replay lag",
			clusterJson:       `{"members": [{"name": "acid-test-cluster-0", "role": "leader", "state": "running", "api_url": "http://192.168.100.1:8008/patroni", "host": "192.168.100.1", "port": 5432, "timeline": 1}, {"name": "acid-test-cluster-1", "role": "replica", "state": "streaming", "api_url": "http://192.168.100.2:8008/patroni", "host": "192.168.100.2", "port": 5432, "timeline": 1, "lag": 2, "replay_lag": 5}, {"name": "acid-test-cluster-2", "role": "replica", "state": "streaming", "api_url": "http://192.168.100.3:8008/patroni", "host": "192.168.100.3", "port": 5432, "timeline": 1, "lag": 1, "replay_lag": 10}]}`,
			syncModeEnabled:   false,
			expectedCandidate: spec.NamespacedName{Namespace: namespace, Name: "acid-test-cluster-1"},
			expectedError:     nil,
		},
		{
			subtest:           "fall back to legacy lag when replay lag is unknown",
			clusterJson:       `{"members": [{"name": "acid-test-cluster-0", "role": "leader", "state": "running", "api_url": "http://192.168.100.1:8008/patroni", "host": "192.168.100.1", "port": 5432, "timeline": 1}, {"name": "acid-test-cluster-1", "role": "replica", "state": "streaming", "api_url": "http://192.168.100.2:8008/patroni", "host": "192.168.100.2", "port": 5432, "timeline": 1, "lag": 5, "replay_lag": "unknown"}, {"name": "acid-test-cluster-2", "role": "replica", "state": "streaming", "api_url": "http://192.168.100.3:8008/patroni", "host": "192.168.100.3", "port": 5432, "timeline": 1, "lag": 2, "replay_lag": "unknown"}]}`,
			syncModeEnabled:   false,
			expectedCandidate: spec.NamespacedName{Namespace: namespace, Name: "acid-test-cluster-2"},
			expectedError:     nil,
		},
		{
			subtest:           "use legacy lag consistently when replay lag is mixed",
			clusterJson:       `{"members": [{"name": "acid-test-cluster-0", "role": "leader", "state": "running", "api_url": "http://192.168.100.1:8008/patroni", "host": "192.168.100.1", "port": 5432, "timeline": 1}, {"name": "acid-test-cluster-1", "role": "replica", "state": "streaming", "api_url": "http://192.168.100.2:8008/patroni", "host": "192.168.100.2", "port": 5432, "timeline": 1, "lag": 1, "replay_lag": 100}, {"name": "acid-test-cluster-2", "role": "replica", "state": "streaming", "api_url": "http://192.168.100.3:8008/patroni", "host": "192.168.100.3", "port": 5432, "timeline": 1, "lag": 2, "replay_lag": "unknown"}]}`,
			syncModeEnabled:   false,
			expectedCandidate: spec.NamespacedName{Namespace: namespace, Name: "acid-test-cluster-1"},
			expectedError:     nil,
		},
		{
			subtest:           "choose sync standby with lowest replay lag",
			clusterJson:       `{"members": [{"name": "acid-test-cluster-0", "role": "leader", "state": "running", "api_url": "http://192.168.100.1:8008/patroni", "host": "192.168.100.1", "port": 5432, "timeline": 1}, {"name": "acid-test-cluster-1", "role": "sync_standby", "state": "streaming", "api_url": "http://192.168.100.2:8008/patroni", "host": "192.168.100.2", "port": 5432, "timeline": 1, "lag": 2, "replay_lag": 5}, {"name": "acid-test-cluster-2", "role": "sync_standby", "state": "streaming", "api_url": "http://192.168.100.3:8008/patroni", "host": "192.168.100.3", "port": 5432, "timeline": 1, "lag": 1, "replay_lag": 10}, {"name": "acid-test-cluster-3", "role": "sync_standby", "state": "running", "api_url": "http://192.168.100.4:8008/patroni", "host": "192.168.100.4", "port": 5432, "timeline": 1, "lag": 0, "replay_lag": 1}]}`,
			syncModeEnabled:   true,
			expectedCandidate: spec.NamespacedName{Namespace: namespace, Name: "acid-test-cluster-1"},
			expectedError:     nil,
		},
		{
			subtest:           "choose first replica when lag is equal everywhere",
			clusterJson:       `{"members": [{"name": "acid-test-cluster-0", "role": "leader", "state": "running", "api_url": "http://192.168.100.1:8008/patroni", "host": "192.168.100.1", "port": 5432, "timeline": 1}, {"name": "acid-test-cluster-1", "role": "replica", "state": "streaming", "api_url": "http://192.168.100.2:8008/patroni", "host": "192.168.100.2", "port": 5432, "timeline": 1, "lag": 5}, {"name": "acid-test-cluster-2", "role": "replica", "state": "running", "api_url": "http://192.168.100.3:8008/patroni", "host": "192.168.100.3", "port": 5432, "timeline": 1, "lag": 5}]}`,
			syncModeEnabled:   false,
			expectedCandidate: spec.NamespacedName{Namespace: namespace, Name: "acid-test-cluster-1"},
			expectedError:     nil,
		},
		{
			subtest:           "no running replica available",
			clusterJson:       `{"members": [{"name": "acid-test-cluster-0", "role": "leader", "state": "running", "api_url": "http://192.168.100.1:8008/patroni", "host": "192.168.100.1", "port": 5432, "timeline": 2}, {"name": "acid-test-cluster-1", "role": "replica", "state": "starting", "api_url": "http://192.168.100.2:8008/patroni", "host": "192.168.100.2", "port": 5432, "timeline": 2}]}`,
			syncModeEnabled:   false,
			expectedCandidate: spec.NamespacedName{},
			expectedError:     fmt.Errorf("failed to get Patroni cluster members: unexpected end of JSON input"),
		},
		{
			subtest:           "only streaming replicas are eligible",
			clusterJson:       `{"members": [{"name": "acid-test-cluster-0", "role": "leader", "state": "running", "api_url": "http://192.168.100.1:8008/patroni", "host": "192.168.100.1", "port": 5432, "timeline": 1}, {"name": "acid-test-cluster-1", "role": "replica", "state": "streaming", "api_url": "http://192.168.100.2:8008/patroni", "host": "192.168.100.2", "port": 5432, "timeline": 1, "lag": 5}, {"name": "acid-test-cluster-2", "role": "replica", "state": "in archive recovery", "api_url": "http://192.168.100.3:8008/patroni", "host": "192.168.100.3", "port": 5432, "timeline": 1, "lag": 0}, {"name": "acid-test-cluster-3", "role": "replica", "state": "running", "api_url": "http://192.168.100.4:8008/patroni", "host": "192.168.100.4", "port": 5432, "timeline": 1, "lag": 1}]}`,
			patroniVersion:    "3.0.4",
			syncModeEnabled:   false,
			expectedCandidate: spec.NamespacedName{Namespace: namespace, Name: "acid-test-cluster-1"},
			expectedError:     nil,
		},
		{
			subtest:           "legacy Patroni may select a running replica",
			clusterJson:       `{"members": [{"name": "acid-test-cluster-0", "role": "leader", "state": "running", "api_url": "http://192.168.100.1:8008/patroni", "host": "192.168.100.1", "port": 5432, "timeline": 1}, {"name": "acid-test-cluster-1", "role": "replica", "state": "running", "api_url": "http://192.168.100.2:8008/patroni", "host": "192.168.100.2", "port": 5432, "timeline": 1, "lag": 1}, {"name": "acid-test-cluster-2", "role": "replica", "state": "streaming", "api_url": "http://192.168.100.3:8008/patroni", "host": "192.168.100.3", "port": 5432, "timeline": 1, "lag": 5}]}`,
			patroniVersion:    "3.0.3",
			syncModeEnabled:   false,
			expectedCandidate: spec.NamespacedName{Namespace: namespace, Name: "acid-test-cluster-1"},
			expectedError:     nil,
		},
	}

	for _, tt := range tests {
		mockClient := mocks.NewMockHTTPClient(ctrl)
		clusterResponses := 0
		mockClient.EXPECT().Get(gomock.Any()).DoAndReturn(func(url string) (*http.Response, error) {
			var body string
			if strings.HasSuffix(url, "/patroni") {
				version := tt.patroniVersion
				if version == "" {
					version = "4.1.0"
				}
				body = fmt.Sprintf(`{"patroni":{"version":%q}}`, version)
			} else {
				clusterResponses++
				body = tt.clusterJson
				if clusterResponses > 1 {
					body = ""
				}
			}
			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		}).AnyTimes()

		p := patroni.New(patroniLogger, mockClient)
		cluster.patroni = p
		mockMasterPod := newMockPod("192.168.100.1")
		mockMasterPod.Namespace = namespace
		cluster.Spec.Patroni.SynchronousMode = tt.syncModeEnabled

		candidate, err := cluster.getSwitchoverCandidate(mockMasterPod)
		if err != nil && err.Error() != tt.expectedError.Error() {
			t.Errorf("%s - %s: unexpected error, %v", testName, tt.subtest, err)
		}

		if candidate != tt.expectedCandidate {
			t.Errorf("%s - %s: unexpect switchover candidate, got %s, expected %s", testName, tt.subtest, candidate, tt.expectedCandidate)
		}
	}
}

func TestGetPatroniVersionRetriesRequestFailure(t *testing.T) {
	cluster := New(
		Config{OpConfig: config.Config{
			PatroniAPICheckInterval: &metav1.Duration{Duration: time.Millisecond},
			PatroniAPICheckTimeout:  &metav1.Duration{Duration: 10 * time.Millisecond},
		}},
		k8sutil.KubernetesClient{}, acidv1.Postgresql{}, logger, eventRecorder)
	mockClient := mocks.NewMockHTTPClient(gomock.NewController(t))
	cluster.patroni = patroni.New(patroniLogger, mockClient)
	requests := 0
	mockClient.EXPECT().Get("http://192.168.100.1:8008/patroni").DoAndReturn(func(string) (*http.Response, error) {
		requests++
		if requests == 1 {
			return nil, fmt.Errorf("temporary connection failure")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"patroni":{"version":"4.1.0"}}`)),
		}, nil
	}).Times(2)

	version, err := cluster.getPatroniVersion(newMockPod("192.168.100.1"))
	if err != nil {
		t.Fatalf("getPatroniVersion() returned an error: %v", err)
	}
	if version.String() != "4.1.0" {
		t.Fatalf("getPatroniVersion() = %s, want 4.1.0", version)
	}

	cluster.OpConfig.PatroniAPICheckTimeout.Duration = 2 * time.Millisecond
	exhaustedClient := mocks.NewMockHTTPClient(gomock.NewController(t))
	cluster.patroni = patroni.New(patroniLogger, exhaustedClient)
	exhaustedClient.EXPECT().Get("http://192.168.100.1:8008/patroni").Return(nil, fmt.Errorf("temporary connection failure")).Times(2)
	_, err = cluster.getPatroniVersion(newMockPod("192.168.100.1"))
	if err == nil || !strings.Contains(err.Error(), "still failing after 2 retries") ||
		!strings.Contains(err.Error(), "temporary connection failure") {
		t.Fatalf("expected retry and request errors to be preserved, got %v", err)
	}
}

func TestPodIsNotRunning(t *testing.T) {
	tests := []struct {
		subtest  string
		pod      v1.Pod
		expected bool
	}{
		{
			subtest: "pod with no status reported yet",
			pod: v1.Pod{
				Status: v1.PodStatus{},
			},
			expected: false,
		},
		{
			subtest: "pod running with all containers ready",
			pod: v1.Pod{
				Status: v1.PodStatus{
					Phase: v1.PodRunning,
					ContainerStatuses: []v1.ContainerStatus{
						{
							State: v1.ContainerState{
								Running: &v1.ContainerStateRunning{},
							},
						},
					},
				},
			},
			expected: false,
		},
		{
			subtest: "pod in pending phase",
			pod: v1.Pod{
				Status: v1.PodStatus{
					Phase: v1.PodPending,
				},
			},
			expected: true,
		},
		{
			subtest: "pod running but container in CreateContainerConfigError",
			pod: v1.Pod{
				Status: v1.PodStatus{
					Phase: v1.PodRunning,
					ContainerStatuses: []v1.ContainerStatus{
						{
							State: v1.ContainerState{
								Waiting: &v1.ContainerStateWaiting{
									Reason:  "CreateContainerConfigError",
									Message: `secret "some-secret" not found`,
								},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			subtest: "pod running but container in CrashLoopBackOff",
			pod: v1.Pod{
				Status: v1.PodStatus{
					Phase: v1.PodRunning,
					ContainerStatuses: []v1.ContainerStatus{
						{
							State: v1.ContainerState{
								Waiting: &v1.ContainerStateWaiting{
									Reason: "CrashLoopBackOff",
								},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			subtest: "pod running but container terminated",
			pod: v1.Pod{
				Status: v1.PodStatus{
					Phase: v1.PodRunning,
					ContainerStatuses: []v1.ContainerStatus{
						{
							State: v1.ContainerState{
								Terminated: &v1.ContainerStateTerminated{
									ExitCode: 137,
								},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			subtest: "pod running with mixed container states - one healthy one broken",
			pod: v1.Pod{
				Status: v1.PodStatus{
					Phase: v1.PodRunning,
					ContainerStatuses: []v1.ContainerStatus{
						{
							State: v1.ContainerState{
								Running: &v1.ContainerStateRunning{},
							},
						},
						{
							State: v1.ContainerState{
								Waiting: &v1.ContainerStateWaiting{
									Reason: "CreateContainerConfigError",
								},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			subtest: "pod in failed phase",
			pod: v1.Pod{
				Status: v1.PodStatus{
					Phase: v1.PodFailed,
				},
			},
			expected: true,
		},
		{
			subtest: "pod running with multiple healthy containers",
			pod: v1.Pod{
				Status: v1.PodStatus{
					Phase: v1.PodRunning,
					ContainerStatuses: []v1.ContainerStatus{
						{
							State: v1.ContainerState{
								Running: &v1.ContainerStateRunning{},
							},
						},
						{
							State: v1.ContainerState{
								Running: &v1.ContainerStateRunning{},
							},
						},
					},
				},
			},
			expected: false,
		},
		{
			subtest: "pod running with ImagePullBackOff",
			pod: v1.Pod{
				Status: v1.PodStatus{
					Phase: v1.PodRunning,
					ContainerStatuses: []v1.ContainerStatus{
						{
							State: v1.ContainerState{
								Waiting: &v1.ContainerStateWaiting{
									Reason: "ImagePullBackOff",
								},
							},
						},
					},
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.subtest, func(t *testing.T) {
			result := podIsNotRunning(&tt.pod)
			if result != tt.expected {
				t.Errorf("podIsNotRunning() = %v, expected %v", result, tt.expected)
			}
		})
	}
}

func TestAllPodsRunning(t *testing.T) {
	client, _ := newFakeK8sSyncClient()

	var cluster = New(
		Config{
			OpConfig: config.Config{
				Resources: config.Resources{
					ClusterLabels:    map[string]string{"application": "spilo"},
					ClusterNameLabel: "cluster-name",
					PodRoleLabel:     "spilo-role",
				},
			},
		}, client, acidv1.Postgresql{}, logger, eventRecorder)

	tests := []struct {
		subtest  string
		pods     []v1.Pod
		expected bool
	}{
		{
			subtest: "all pods running",
			pods: []v1.Pod{
				{
					Status: v1.PodStatus{
						Phase: v1.PodRunning,
						ContainerStatuses: []v1.ContainerStatus{
							{State: v1.ContainerState{Running: &v1.ContainerStateRunning{}}},
						},
					},
				},
				{
					Status: v1.PodStatus{
						Phase: v1.PodRunning,
						ContainerStatuses: []v1.ContainerStatus{
							{State: v1.ContainerState{Running: &v1.ContainerStateRunning{}}},
						},
					},
				},
			},
			expected: true,
		},
		{
			subtest: "one pod not running",
			pods: []v1.Pod{
				{
					Status: v1.PodStatus{
						Phase: v1.PodRunning,
						ContainerStatuses: []v1.ContainerStatus{
							{State: v1.ContainerState{Running: &v1.ContainerStateRunning{}}},
						},
					},
				},
				{
					Status: v1.PodStatus{
						Phase: v1.PodRunning,
						ContainerStatuses: []v1.ContainerStatus{
							{
								State: v1.ContainerState{
									Waiting: &v1.ContainerStateWaiting{
										Reason: "CreateContainerConfigError",
									},
								},
							},
						},
					},
				},
			},
			expected: false,
		},
		{
			subtest: "all pods not running",
			pods: []v1.Pod{
				{
					Status: v1.PodStatus{
						Phase: v1.PodPending,
					},
				},
				{
					Status: v1.PodStatus{
						Phase: v1.PodRunning,
						ContainerStatuses: []v1.ContainerStatus{
							{
								State: v1.ContainerState{
									Waiting: &v1.ContainerStateWaiting{
										Reason: "CrashLoopBackOff",
									},
								},
							},
						},
					},
				},
			},
			expected: false,
		},
		{
			subtest:  "empty pod list",
			pods:     []v1.Pod{},
			expected: true,
		},
		{
			subtest: "pods with no status reported yet",
			pods: []v1.Pod{
				{
					Status: v1.PodStatus{},
				},
				{
					Status: v1.PodStatus{},
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.subtest, func(t *testing.T) {
			result := cluster.allPodsRunning(tt.pods)
			if result != tt.expected {
				t.Errorf("allPodsRunning() = %v, expected %v", result, tt.expected)
			}
		})
	}
}
