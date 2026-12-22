package cluster

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	informers "k8s.io/client-go/informers/core/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
)

type testPodInformer struct {
	cache.SharedIndexInformer
	synced atomic.Bool
}

func (informer *testPodInformer) HasSynced() bool {
	return informer.synced.Load()
}

func newTestPodInformer(t *testing.T, pods ...*v1.Pod) *testPodInformer {
	t.Helper()
	informer := &testPodInformer{SharedIndexInformer: cache.NewSharedIndexInformer(nil, &v1.Pod{}, 0, cache.Indexers{})}
	informer.synced.Store(true)
	for _, pod := range pods {
		if err := informer.GetStore().Add(pod.DeepCopy()); err != nil {
			t.Fatal(err)
		}
	}
	return informer
}

func updateTestPodState(t *testing.T, c *Cluster, pod *v1.Pod, eventType PodEventType) {
	t.Helper()
	var err error
	if eventType == PodEventDelete {
		err = c.PodInformer.GetStore().Delete(pod)
	} else {
		err = c.PodInformer.GetStore().Update(pod.DeepCopy())
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := c.processPodEvent(PodEvent{PodName: types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}, EventType: eventType, CurPod: pod}, false); err != nil {
		t.Fatal(err)
	}
}

func newPodWaitCluster(t *testing.T, pods ...*v1.Pod) *Cluster {
	t.Helper()
	opConfig := config.Config{}
	opConfig.PodRoleLabel = "spilo-role"
	opConfig.PodDeletionWaitTimeout = &metav1.Duration{Duration: 50 * time.Millisecond}
	opConfig.PodLabelWaitTimeout = &metav1.Duration{Duration: 50 * time.Millisecond}
	client := k8sfake.NewSimpleClientset()
	for _, pod := range pods {
		if err := client.Tracker().Add(pod.DeepCopy()); err != nil {
			t.Fatal(err)
		}
	}
	return New(Config{OpConfig: opConfig, PodInformer: newTestPodInformer(t, pods...)},
		k8sutil.KubernetesClient{PodsGetter: client.CoreV1()}, acidv1.Postgresql{}, logger, record.NewFakeRecorder(10))
}

func TestPodWaitCurrentState(t *testing.T) {
	name := spec.NamespacedName{Namespace: "default", Name: "acid-test-0"}
	old := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: name.Namespace, Name: name.Name, UID: "old", Labels: map[string]string{"spilo-role": "replica"}}}
	replacement := old.DeepCopy()
	replacement.UID = "new"
	replacement.Labels["spilo-role"] = "master"
	masterRole := Master
	for _, scenario := range []string{"before subscription", "before wait", "coalesced", "between waits", "between check and receive"} {
		t.Run(scenario, func(t *testing.T) {
			c := newPodWaitCluster(t, old)
			if scenario == "before subscription" {
				updateTestPodState(t, c, replacement, PodEventAdd)
			}
			subscriber := c.registerPodSubscriber(name)
			defer c.unregisterPodSubscriber(subscriber)
			switch scenario {
			case "before wait":
				updateTestPodState(t, c, replacement, PodEventAdd)
			case "coalesced":
				updateTestPodState(t, c, old, PodEventUpdate)
				updateTestPodState(t, c, old, PodEventDelete)
				updateTestPodState(t, c, replacement, PodEventAdd)
				if len(subscriber.notify) != 1 {
					t.Fatal("notifications were not coalesced")
				}
			case "between waits":
				updateTestPodState(t, c, old, PodEventDelete)
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if err := c.waitForPodDeletion(ctx, subscriber, old.UID); err != nil {
					t.Fatal(err)
				}
				updateTestPodState(t, c, replacement, PodEventAdd)
			case "between check and receive":
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				checks := 0
				_, err := c.waitForPodState(ctx, subscriber, nil, func(pod *v1.Pod) bool {
					checks++
					if checks == 1 {
						updateTestPodState(t, c, replacement, PodEventAdd)
						return false
					}
					return pod != nil && pod.UID == replacement.UID
				})
				if err != nil || checks != 2 {
					t.Fatalf("missed update between check and receive: checks=%d, error=%v", checks, err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := c.waitForPodDeletion(ctx, subscriber, old.UID); err != nil {
				t.Fatal(err)
			}
			pod, err := c.waitForPodLabel(subscriber, nil, &masterRole, old.UID)
			if err != nil || pod.UID != replacement.UID {
				t.Fatalf("expected labelled replacement, got pod=%v, error=%v", pod, err)
			}
			pod.Labels["spilo-role"] = "changed locally"
			cached, _, _ := c.PodInformer.GetStore().GetByKey(name.String())
			if cached.(*v1.Pod).Labels["spilo-role"] != "master" {
				t.Fatal("wait returned a mutable informer-owned pod")
			}
		})
	}
}

func TestPodWaitTimeouts(t *testing.T) {
	name := spec.NamespacedName{Namespace: "default", Name: "acid-test-0"}
	t.Run("empty cache must synchronize before confirming deletion", func(t *testing.T) {
		c := newPodWaitCluster(t)
		informer := c.PodInformer.(*testPodInformer)
		informer.synced.Store(false)
		subscriber := c.registerPodSubscriber(name)
		defer c.unregisterPodSubscriber(subscriber)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		if err := c.waitForPodDeletion(ctx, subscriber, "old"); err == nil {
			t.Fatal("unsynchronized empty cache was treated as a deletion")
		}
		informer.synced.Store(true)
		ctx, cancelSynced := context.WithTimeout(context.Background(), time.Second)
		defer cancelSynced()
		if err := c.waitForPodDeletion(ctx, subscriber, "old"); err != nil {
			t.Fatalf("synchronized absence did not confirm deletion: %v", err)
		}
	})
	for _, scenario := range []string{"replica is not master", "terminating", "terminating label", "original UID", "deleted label", "stale delete event", "unsynchronized", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: name.Namespace, Name: name.Name, UID: "old", Labels: map[string]string{"spilo-role": "master"}}}
			if scenario == "replica is not master" {
				pod.Labels["spilo-role"] = "replica"
			}
			if scenario == "terminating" || scenario == "terminating label" {
				now := metav1.Now()
				pod.DeletionTimestamp = &now
			}
			c := newPodWaitCluster(t, pod)
			subscriber := c.registerPodSubscriber(name)
			defer c.unregisterPodSubscriber(subscriber)
			if scenario == "deleted label" {
				updateTestPodState(t, c, pod, PodEventDelete)
			}
			if scenario == "stale delete event" {
				if err := c.processPodEvent(PodEvent{PodName: types.NamespacedName(name), EventType: PodEventDelete, CurPod: pod}, false); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "unsynchronized" {
				c.PodInformer.(*testPodInformer).synced.Store(false)
			}
			stopCh := make(chan struct{})
			if scenario == "cancelled" {
				close(stopCh)
			}
			start := time.Now()
			var err error
			if scenario == "stale delete event" || scenario == "terminating" || scenario == "unsynchronized" {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
				defer cancel()
				err = c.waitForPodDeletion(ctx, subscriber, pod.UID)
			} else {
				role := Master
				var excluded types.UID
				if scenario == "original UID" {
					excluded = pod.UID
				}
				_, err = c.waitForPodLabel(subscriber, stopCh, &role, excluded)
			}
			if err == nil || time.Since(start) > time.Second {
				t.Fatalf("expected a bounded failed wait, got %v after %v", err, time.Since(start))
			}
		})
	}
}

func TestPodWaitConcurrentSubscribers(t *testing.T) {
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "acid-test-0", UID: "new", Labels: map[string]string{"spilo-role": "replica"}}}
	c := newPodWaitCluster(t, pod)
	c.OpConfig.PodLabelWaitTimeout.Duration = time.Second
	name := spec.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}
	first := c.registerPodSubscriber(name)
	second := c.registerPodSubscriber(name)
	defer c.unregisterPodSubscriber(first)
	defer c.unregisterPodSubscriber(second)
	results := make(chan error, 2)
	for _, subscriber := range []*podSubscription{first, second} {
		go func(subscriber *podSubscription) {
			role := Master
			_, err := c.waitForPodLabel(subscriber, nil, &role, "")
			results <- err
		}(subscriber)
	}
	var workers sync.WaitGroup
	for worker := 0; worker < 4; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for iteration := 0; iteration < 100; iteration++ {
				subscriber := c.registerPodSubscriber(name)
				_ = c.processPodEvent(PodEvent{PodName: types.NamespacedName(name)}, false)
				c.unregisterPodSubscriber(subscriber)
			}
		}()
	}
	promoted := pod.DeepCopy()
	promoted.Labels["spilo-role"] = "master"
	updateTestPodState(t, c, promoted, PodEventUpdate)
	for result := 0; result < 2; result++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	workers.Wait()
}

func TestPodCleanupCurrentState(t *testing.T) {
	name := spec.NamespacedName{Namespace: "default", Name: "acid-test-0"}
	t.Run("UID guarded deletion races with NotFound", func(t *testing.T) {
		old := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: name.Namespace, Name: name.Name, UID: "old"}}
		client := k8sfake.NewSimpleClientset(old)
		c := newPodWaitCluster(t, old)
		c.KubeClient.PodsGetter = client.CoreV1()
		client.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			options := action.(k8stesting.DeleteAction).GetDeleteOptions()
			if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != old.UID {
				t.Fatal("cleanup did not guard the original UID")
			}
			updateTestPodState(t, c, old, PodEventDelete)
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, name.Name)
		})
		if err := c.deletePod(name); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("already deleted", func(t *testing.T) {
		c := newPodWaitCluster(t)
		if err := c.deletePod(name); err != nil {
			t.Fatal(err)
		}
		if len(c.podSubscribers) != 0 {
			t.Fatal("cleanup leaked a subscription")
		}
	})
	t.Run("terminating pod replaced", func(t *testing.T) {
		now := metav1.Now()
		old := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: name.Namespace, Name: name.Name, UID: "old", DeletionTimestamp: &now}}
		c := newPodWaitCluster(t, old)
		replacement := old.DeepCopy()
		replacement.UID = "new"
		replacement.DeletionTimestamp = nil
		updateTestPodState(t, c, replacement, PodEventAdd)
		if err := c.deletePod(name); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("recreation waits for replacement", func(t *testing.T) {
		oldPod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: name.Namespace, Name: name.Name, UID: "old"}}
		replacement := oldPod.DeepCopy()
		replacement.UID = "new"
		replacement.Labels = map[string]string{"spilo-role": "replica"}
		client := k8sfake.NewSimpleClientset(oldPod)
		c := newPodWaitCluster(t, oldPod)
		c.KubeClient.PodsGetter = client.CoreV1()
		client.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			updateTestPodState(t, c, oldPod, PodEventDelete)
			updateTestPodState(t, c, replacement, PodEventAdd)
			return true, nil, nil
		})

		if got, err := c.recreatePod(name); err != nil || got.UID != replacement.UID {
			t.Fatalf("expected replacement pod: pod=%v, error=%v", got, err)
		}
	})
}

func TestRecreatePodIgnoresStaleInformerPod(t *testing.T) {
	podName := spec.NamespacedName{Namespace: "default", Name: "acid-test-0"}
	c := newPodWaitCluster(t)
	c.OpConfig.PodLabelWaitTimeout.Duration = time.Second
	stalePod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: podName.Namespace,
		Name:      podName.Name,
		UID:       "old",
		Labels:    map[string]string{"spilo-role": "replica"},
	}}
	updateTestPodState(t, c, stalePod, PodEventAdd)
	replacement := stalePod.DeepCopy()
	replacement.UID = "new"

	go func() {
		<-time.After(50 * time.Millisecond)
		updateTestPodState(t, c, replacement, PodEventAdd)
	}()

	got, err := c.recreatePod(podName)
	if err != nil {
		t.Fatalf("failed to wait for replacement pod: %v", err)
	}
	if got.UID != replacement.UID {
		t.Fatalf("expected replacement UID %q, got %q", replacement.UID, got.UID)
	}
}

func TestPodWaitInformerReconnect(t *testing.T) {
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "acid-test-0", UID: "old"}}
	client := k8sfake.NewSimpleClientset(pod)
	watcher := watch.NewRaceFreeFake()
	watchStarted := make(chan struct{})
	var firstWatch sync.Once
	client.PrependWatchReactor("pods", func(action k8stesting.Action) (bool, watch.Interface, error) {
		handled := false
		firstWatch.Do(func() {
			handled = true
			close(watchStarted)
		})
		if handled {
			return true, watcher, nil
		}
		return false, nil, nil
	})
	c := newPodWaitCluster(t)
	c.OpConfig.PodLabelWaitTimeout.Duration = 5 * time.Second
	c.PodInformer = informers.NewPodInformer(client, pod.Namespace, 0, cache.Indexers{})
	_, err := c.PodInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			_ = c.processPodEvent(PodEvent{PodName: types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}}, false)
		},
		UpdateFunc: func(prev, cur interface{}) {
			_ = c.processPodEvent(PodEvent{PodName: types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}}, false)
		},
		DeleteFunc: func(obj interface{}) {
			_ = c.processPodEvent(PodEvent{PodName: types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}}, false)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.PodInformer.Run(stopCh)
	}()
	t.Cleanup(func() { close(stopCh); <-done })
	subscriber := c.registerPodSubscriber(spec.NamespacedName{Namespace: pod.Namespace, Name: pod.Name})
	defer c.unregisterPodSubscriber(subscriber)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !cache.WaitForCacheSync(ctx.Done(), c.PodInformer.HasSynced) {
		t.Fatal("informer did not synchronize")
	}
	select {
	case <-watchStarted:
	case <-ctx.Done():
		t.Fatal("watch did not start")
	}
	result := make(chan error, 1)
	go func() {
		role := Master
		got, err := c.waitForPodLabel(subscriber, nil, &role, pod.UID)
		if err == nil && got.UID != "new" {
			err = fmt.Errorf("returned old pod after reconnect")
		}
		result <- err
	}()
	resource := v1.SchemeGroupVersion.WithResource("pods")
	if err := client.Tracker().Delete(resource, pod.Namespace, pod.Name); err != nil {
		t.Fatal(err)
	}
	replacement := pod.DeepCopy()
	replacement.UID = "new"
	replacement.Labels = map[string]string{"spilo-role": "master"}
	if err := client.Tracker().Create(resource, replacement, pod.Namespace); err != nil {
		t.Fatal(err)
	}
	watcher.Error(&metav1.Status{Status: metav1.StatusFailure, Reason: metav1.StatusReasonExpired, Code: 410})
	watcher.Stop()
	if err := <-result; err != nil {
		t.Fatalf("wait did not reconcile relisted replacement: %v", err)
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
			c := New(Config{OpConfig: opConfig, PodInformer: newTestPodInformer(t, oldPod)}, k8sutil.KubernetesClient{PodsGetter: client.CoreV1(), NodesGetter: client.CoreV1()},
				acidv1.Postgresql{ObjectMeta: metav1.ObjectMeta{Name: "acid-test-cluster", Namespace: podName.Namespace}}, logger, record.NewFakeRecorder(2))
			replicas := int32(1)
			c.Statefulset = &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Replicas: &replicas}}
			// A single-member cluster must not make any Patroni switchover request,
			// especially to the IP of the deleted pod.
			c.patroni = patroni.New(patroniLogger, mocks.NewMockHTTPClient(gomock.NewController(t)))
			deletions := 0
			client.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				deletions++
				options := action.(k8stesting.DeleteAction).GetDeleteOptions()
				if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != oldPod.UID {
					t.Fatalf("delete did not require the original UID: %#v", options)
				}
				if options.PropagationPolicy == nil || *options.PropagationPolicy != metav1.DeletePropagationOrphan {
					t.Fatalf("delete did not preserve the propagation policy: %#v", options)
				}
				if tt.deleteError != nil {
					return true, nil, tt.deleteError
				}
				updateTestPodState(t, c, oldPod, PodEventDelete)
				updateTestPodState(t, c, newPod, PodEventAdd)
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
			if len(c.podSubscribers) != 0 {
				t.Fatal("pod event subscription was not removed")
			}
		})
	}
}

func TestRecreatePodDoesNotDeleteConcurrentReplacement(t *testing.T) {
	podName := spec.NamespacedName{Namespace: "default", Name: "acid-test-cluster-0"}
	oldPod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podName.Name, Namespace: podName.Namespace, UID: "old"}}
	replacement := oldPod.DeepCopy()
	replacement.UID = "new"
	client := k8sfake.NewSimpleClientset(oldPod)
	opConfig := config.Config{}
	opConfig.PodDeletionWaitTimeout = &metav1.Duration{Duration: 20 * time.Millisecond}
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
	opConfig.PatroniAPICheckInterval = &metav1.Duration{Duration: time.Millisecond}
	opConfig.PatroniAPICheckTimeout = &metav1.Duration{Duration: time.Second}
	c := New(Config{OpConfig: opConfig, PodInformer: newTestPodInformer(t, master, replica)}, k8sutil.KubernetesClient{PodsGetter: client.CoreV1(), NodesGetter: client.CoreV1()},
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
		updateTestPodState(t, c, promoted, PodEventUpdate)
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
