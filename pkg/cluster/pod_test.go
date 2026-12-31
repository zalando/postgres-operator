package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/zalando/postgres-operator/v2/mocks"
	acidv1 "github.com/zalando/postgres-operator/v2/pkg/apis/acid.zalan.do/v1"
	fakeacidv1 "github.com/zalando/postgres-operator/v2/pkg/generated/clientset/versioned/fake"
	"github.com/zalando/postgres-operator/v2/pkg/spec"
	"github.com/zalando/postgres-operator/v2/pkg/util/config"
	"github.com/zalando/postgres-operator/v2/pkg/util/constants"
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

func setTestPodIRSA(pod *v1.Pod, roleARN string) {
	pod.Spec.Volumes = nil
	if roleARN != "" {
		pod.Spec.Volumes = []v1.Volume{{
			Name: "aws-iam-token",
			VolumeSource: v1.VolumeSource{Projected: &v1.ProjectedVolumeSource{
				Sources: []v1.VolumeProjection{{ServiceAccountToken: &v1.ServiceAccountTokenProjection{
					Audience: "sts.amazonaws.com", Path: "token",
				}}},
			}},
		}}
	}
	for _, containers := range [][]v1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for index := range containers {
			container := &containers[index]
			env := make([]v1.EnvVar, 0)
			for _, variable := range container.Env {
				if variable.Name != "AWS_ROLE_ARN" && variable.Name != "AWS_WEB_IDENTITY_TOKEN_FILE" {
					env = append(env, variable)
				}
			}
			container.Env = env
			container.VolumeMounts = nil
			if roleARN != "" {
				container.Env = append(container.Env,
					v1.EnvVar{Name: "AWS_ROLE_ARN", Value: roleARN},
					v1.EnvVar{Name: "AWS_WEB_IDENTITY_TOKEN_FILE", Value: "/var/run/secrets/eks.amazonaws.com/serviceaccount/token"})
				container.VolumeMounts = []v1.VolumeMount{{Name: "aws-iam-token", MountPath: "/var/run/secrets/eks.amazonaws.com/serviceaccount"}}
			}
		}
	}
}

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

func TestPodIRSAContainerSelection(t *testing.T) {
	for _, tt := range []struct {
		name       string
		role       string
		containers []v1.Container
		init       []v1.Container
		skip       string
		want       bool
	}{
		{name: "enable", role: "new", containers: []v1.Container{{Name: "postgres"}}, want: true},
		{name: "matching", role: "new", containers: []v1.Container{{Name: "postgres", Env: []v1.EnvVar{{Name: "AWS_ROLE_ARN", Value: "new"}}}}},
		{name: "stale", role: "new", containers: []v1.Container{{Name: "postgres", Env: []v1.EnvVar{{Name: "AWS_ROLE_ARN", Value: "old"}}}}, want: true},
		{name: "disabled custom role", containers: []v1.Container{{Name: "postgres", Env: []v1.EnvVar{{Name: "AWS_ROLE_ARN", Value: "old"}}}}},
		{name: "disabled custom token", containers: []v1.Container{{Name: "postgres", Env: []v1.EnvVar{{Name: "AWS_WEB_IDENTITY_TOKEN_FILE", Value: "/custom/token"}}}}},
		{name: "disabled", containers: []v1.Container{{Name: "postgres"}}},
		{name: "sidecar must receive injection", role: "new", containers: []v1.Container{{Name: "postgres", Env: []v1.EnvVar{{Name: "AWS_ROLE_ARN", Value: "new"}}}, {Name: "sidecar"}}, want: true},
		{name: "skip sidecar", role: "new", containers: []v1.Container{{Name: "postgres", Env: []v1.EnvVar{{Name: "AWS_ROLE_ARN", Value: "new"}}}, {Name: "sidecar"}}, skip: "sidecar"},
		{name: "init must receive injection", role: "new", containers: []v1.Container{{Name: "postgres", Env: []v1.EnvVar{{Name: "AWS_ROLE_ARN", Value: "new"}}}}, init: []v1.Container{{Name: "init"}}, want: true},
		{name: "skip init", role: "new", containers: []v1.Container{{Name: "postgres", Env: []v1.EnvVar{{Name: "AWS_ROLE_ARN", Value: "new"}}}}, init: []v1.Container{{Name: "init"}}, skip: "init"},
		{name: "skip all", role: "new", containers: []v1.Container{{Name: "postgres"}, {Name: "sidecar"}}, init: []v1.Container{{Name: "init"}}, skip: "postgres,sidecar,init"},
		{name: "leading space is not a skip", role: "new", containers: []v1.Container{{Name: "postgres"}}, skip: " postgres", want: true},
		{name: "quoted CSV skip", role: "new", containers: []v1.Container{{Name: "postgres"}}, skip: `"postgres"`},
		{name: "unresolved role", role: "new", containers: []v1.Container{{Name: "postgres", Env: []v1.EnvVar{{Name: "AWS_ROLE_ARN", ValueFrom: &v1.EnvVarSource{}}}}}, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"eks.amazonaws.com/skip-containers": tt.skip}},
				Spec:       v1.PodSpec{Containers: tt.containers, InitContainers: tt.init},
			}
			originalEnv := make(map[string][]v1.EnvVar)
			for _, group := range [][]v1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
				for _, container := range group {
					originalEnv[container.Name] = container.Env
				}
			}
			setTestPodIRSA(pod, tt.role)
			for _, group := range [][]v1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
				for index := range group {
					container := &group[index]
					env := make([]v1.EnvVar, 0)
					for _, variable := range container.Env {
						if variable.Name != "AWS_ROLE_ARN" {
							env = append(env, variable)
						}
					}
					container.Env = append(env, originalEnv[container.Name]...)
				}
			}
			assert.Equal(t, tt.want, podIRSAInjectionError(pod, tt.role, "sts.amazonaws.com") != nil)
		})
	}
}

func TestSyncStatefulSetAdmittedIRSA(t *testing.T) {
	for _, tt := range []struct {
		name                  string
		oldRole               string
		role                  string
		replacementRole       string
		missingToken          bool
		oldTokenMissing       bool
		oldMountMissing       bool
		podRole               string
		skip                  string
		audience              string
		oldAudience           string
		newAudience           string
		conflictingOverride   bool
		customEnvWhenDisabled bool
		defaultedTemplate     bool
		coolingReplica        bool
		deadPrimary           bool
		explicitProvider      bool
		correctiveSkip        bool
		resetFailsOnce        bool
		failurePatchFails     bool
		markedCooldown        bool
		scaleDown             bool
		wantRotations         int
		wantError             bool
	}{
		{name: "role to role", oldRole: "old", role: "new", replacementRole: "new", wantRotations: 1},
		{name: "scale down excludes stale IRSA pod", oldRole: "old", role: "new", scaleDown: true},
		{name: "primary role to role", oldRole: "old", role: "new", replacementRole: "new", podRole: "master", wantRotations: 1},
		{name: "primary postpones for cooling replica", oldRole: "old", role: "new", replacementRole: "new", podRole: "master", coolingReplica: true, wantError: true},
		{name: "non-running primary recovers with cooling replica", oldRole: "old", role: "new", replacementRole: "new", podRole: "master", coolingReplica: true, deadPrimary: true, wantRotations: 1},
		{name: "matching", oldRole: "new", role: "new", replacementRole: "new"},
		{name: "matching custom audience", oldRole: "new", role: "new", audience: "custom-audience", oldAudience: "custom-audience"},
		{name: "stale audience", oldRole: "new", role: "new", replacementRole: "new", audience: "custom-audience", newAudience: "custom-audience", wantRotations: 1},
		{name: "wrong replacement audience", oldRole: "old", role: "new", replacementRole: "new", audience: "custom-audience", wantRotations: 1, wantError: true},
		{name: "conflicting override before rotation", oldRole: "old", role: "new", conflictingOverride: true, wantError: true},
		{name: "matching role missing token", oldRole: "new", role: "new", oldTokenMissing: true, replacementRole: "new", wantRotations: 1},
		{name: "matching role missing mount", oldRole: "new", role: "new", oldMountMissing: true, replacementRole: "new", wantRotations: 1},
		{name: "matching role missing token replacement still malformed", oldRole: "new", role: "new", oldTokenMissing: true, replacementRole: "new", missingToken: true, wantRotations: 1, wantError: true},
		{name: "enable", role: "new", replacementRole: "new", wantRotations: 1},
		{name: "disable", oldRole: "old", wantRotations: 1},
		{name: "disable replacement retains injected role until natural rotation", oldRole: "old", replacementRole: "old", wantRotations: 1},
		{name: "disabled webhook variables do not rotate unchanged template", oldRole: "old", explicitProvider: true},
		{name: "disabled"},
		{name: "disabled custom AWS configuration", oldRole: "custom", customEnvWhenDisabled: true},
		{name: "defaulted template does not reset cooldown on metadata update", oldRole: "old", role: "new", defaultedTemplate: true},
		{name: "corrective skip resets exhausted retries", oldRole: "old", role: "new", correctiveSkip: true},
		{name: "corrective skip retries failed marker reset", oldRole: "old", role: "new", correctiveSkip: true, resetFailsOnce: true},
		{name: "skipped container", oldRole: "old", role: "new", skip: "postgres"},
		{name: "replacement missing injection", oldRole: "old", role: "new", wantRotations: 1, wantError: true},
		{name: "replacement wrong role", oldRole: "old", role: "new", replacementRole: "old", wantRotations: 1, wantError: true},
		{name: "replacement missing token", oldRole: "old", role: "new", replacementRole: "new", missingToken: true, wantRotations: 1, wantError: true},
		{name: "failure flag patch denied", oldRole: "old", role: "new", failurePatchFails: true, wantRotations: 1, wantError: true},
		{name: "already marked PostgreSQL pod respects cooldown", oldRole: "old", role: "new", markedCooldown: true},
		{name: "disabled already marked pod follows normal rotation", oldRole: "old", explicitProvider: true, markedCooldown: true, wantRotations: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pg := acidv1.Postgresql{
				ObjectMeta: metav1.ObjectMeta{Name: "acid-irsa", Namespace: "test"},
				Spec: acidv1.PostgresSpec{
					NumberOfInstances: 1,
					Volume:            acidv1.Volume{Size: "1Gi"},
					Patroni:           acidv1.Patroni{TTL: 30, LoopWait: 10, RetryTimeout: 10},
				},
			}
			if tt.coolingReplica {
				pg.Spec.NumberOfInstances = 2
			}
			client := k8sfake.NewSimpleClientset(&v1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
				Name: "postgres-pod", Namespace: "test", Annotations: map[string]string{
					"eks.amazonaws.com/role-arn": tt.oldRole,
					"eks.amazonaws.com/audience": tt.audience,
				},
			}})
			if tt.customEnvWhenDisabled {
				account, err := client.CoreV1().ServiceAccounts("test").Get(context.TODO(), "postgres-pod", metav1.GetOptions{})
				assert.NoError(t, err)
				assert.NoError(t, client.Tracker().Update(v1.SchemeGroupVersion.WithResource("serviceaccounts"), account, "test"))
				client.ClearActions()
			}
			cfg := Config{OpConfig: config.Config{
				PodManagementPolicy: "ordered_ready", PodServiceAccountName: "postgres-pod", IRSARoleARN: tt.role,
				PatroniAPICheckInterval: &metav1.Duration{Duration: time.Millisecond},
				PatroniAPICheckTimeout:  &metav1.Duration{Duration: time.Millisecond},
				Resources: config.Resources{
					MinInstances: -1, MaxInstances: -1,
					ResourceCheckInterval:  &metav1.Duration{Duration: time.Millisecond},
					ResourceCheckTimeout:   &metav1.Duration{Duration: time.Second},
					PodDeletionWaitTimeout: &metav1.Duration{Duration: time.Second},
					PodLabelWaitTimeout:    &metav1.Duration{Duration: time.Second},
					ClusterLabels:          map[string]string{"application": "spilo"}, ClusterNameLabel: "cluster-name", PodRoleLabel: "spilo-role",
					DefaultCPURequest: "300m", DefaultCPULimit: "300m", DefaultMemoryRequest: "300Mi", DefaultMemoryLimit: "300Mi",
				},
			}}
			kubeClient := k8sutil.KubernetesClient{
				PodsGetter: client.CoreV1(), ServiceAccountsGetter: client.CoreV1(), StatefulSetsGetter: client.AppsV1(),
				ServicesGetter: client.CoreV1(), SecretsGetter: client.CoreV1(), EndpointsGetter: client.CoreV1(),
				ConfigMapsGetter: client.CoreV1(), PersistentVolumeClaimsGetter: client.CoreV1(),
				PodDisruptionBudgetsGetter: client.PolicyV1(), CronJobsGetter: client.BatchV1(), DeploymentsGetter: client.AppsV1(),
				PostgresqlsGetter: fakeacidv1.NewSimpleClientset(pg.DeepCopy()).AcidV1(),
			}
			c := New(cfg, kubeClient, pg, logger, record.NewFakeRecorder(100))
			c.OpConfig.IRSARoleARN = tt.oldRole
			if tt.explicitProvider {
				c.Spec.Env = []v1.EnvVar{{Name: "SPILO_PROVIDER", Value: "aws"}}
			}
			if tt.customEnvWhenDisabled {
				c.OpConfig.IRSARoleARN = ""
				c.Spec.Env = []v1.EnvVar{{Name: "AWS_ROLE_ARN", Value: "custom"}, {Name: "AWS_WEB_IDENTITY_TOKEN_FILE", Value: "/custom/token"}}
			}
			statefulSet, err := c.generateStatefulSet(&c.Spec)
			c.OpConfig.IRSARoleARN = tt.role
			if tt.scaleDown {
				c.Spec.NumberOfInstances = 0
			}
			if tt.defaultedTemplate && statefulSet != nil {
				statefulSet.Spec.Template.Spec.DNSPolicy = v1.DNSClusterFirst
				statefulSet.Annotations = map[string]string{"external.example/annotation": "old"}
			}
			if !assert.NoError(t, err) || !assert.NoError(t, client.Tracker().Add(statefulSet)) {
				return
			}
			if tt.conflictingOverride {
				c.Spec.Env = []v1.EnvVar{{Name: "AWS_ROLE_ARN", Value: "custom-role"}}
			}
			oldPod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "acid-irsa-0", Namespace: "test", UID: "old-uid", Labels: c.labelsSet(true),
			}, Spec: *statefulSet.Spec.Template.Spec.DeepCopy(), Status: v1.PodStatus{Phase: v1.PodRunning, PodIP: "192.0.2.1"}}
			if tt.skip != "" {
				oldPod.Annotations = map[string]string{"eks.amazonaws.com/skip-containers": tt.skip}
			}
			oldPod.Labels["spilo-role"] = "replica"
			if tt.podRole != "" {
				oldPod.Labels["spilo-role"] = tt.podRole
			}
			if tt.deadPrimary {
				oldPod.Status.Phase = v1.PodPending
			}
			setTestPodIRSA(oldPod, tt.oldRole)
			if tt.markedCooldown {
				value, err := json.Marshal(irsaAdmissionFailure{Attempts: 1, RetryAfter: time.Now().Add(time.Hour)})
				assert.NoError(t, err)
				oldPod.Annotations = map[string]string{rollingUpdatePodAnnotationKey: "true", irsaAdmissionFailureAnnotation: string(value)}
			}
			if tt.customEnvWhenDisabled {
				oldPod.Spec.Containers[0].Env = append(oldPod.Spec.Containers[0].Env, v1.EnvVar{Name: "CUSTOM_AWS_SETTING", Value: "preserve"})
				oldPod.Spec.Volumes = nil
			}
			if tt.correctiveSkip {
				value, err := json.Marshal(irsaAdmissionFailure{Attempts: irsaAdmissionMaxAttempts, RetryAfter: time.Now().Add(time.Hour)})
				assert.NoError(t, err)
				oldPod.Annotations = map[string]string{irsaAdmissionFailureAnnotation: string(value)}
				c.Spec.PodAnnotations = map[string]string{"eks.amazonaws.com/skip-containers": "postgres"}
				c.OpConfig.ResourceCheckInterval = &metav1.Duration{Duration: time.Millisecond}
				c.OpConfig.ResourceCheckTimeout = &metav1.Duration{Duration: time.Second}
			}
			if tt.defaultedTemplate {
				value, err := json.Marshal(irsaAdmissionFailure{Attempts: 1, RetryAfter: time.Now().Add(time.Hour)})
				assert.NoError(t, err)
				oldPod.Annotations = map[string]string{irsaAdmissionFailureAnnotation: string(value)}
			}
			if tt.oldAudience != "" {
				oldPod.Spec.Volumes[0].Projected.Sources[0].ServiceAccountToken.Audience = tt.oldAudience
			}
			if tt.oldTokenMissing {
				oldPod.Spec.Volumes = nil
			}
			if tt.oldMountMissing {
				oldPod.Spec.Containers[0].VolumeMounts = nil
			}
			assert.NoError(t, client.Tracker().Add(oldPod))
			c.PodInformer = newTestPodInformer(t, oldPod)
			if tt.coolingReplica {
				cooling := oldPod.DeepCopy()
				cooling.Name = "acid-irsa-1"
				cooling.UID = "cooling-uid"
				cooling.Labels["spilo-role"] = "replica"
				value, err := json.Marshal(irsaAdmissionFailure{Attempts: 1, RetryAfter: time.Now().Add(time.Hour)})
				assert.NoError(t, err)
				cooling.Annotations = map[string]string{irsaAdmissionFailureAnnotation: string(value)}
				assert.NoError(t, client.Tracker().Add(cooling))
			}
			newPod := oldPod.DeepCopy()
			newPod.Annotations = statefulSet.Spec.Template.Annotations
			newPod.UID = "new-uid"
			setTestPodIRSA(newPod, tt.replacementRole)
			if tt.newAudience != "" {
				newPod.Spec.Volumes[0].Projected.Sources[0].ServiceAccountToken.Audience = tt.newAudience
			}
			if tt.missingToken {
				newPod.Spec.Volumes = nil
			}
			mockHTTP := mocks.NewMockHTTPClient(gomock.NewController(t))
			patroniChecks := 0
			mockHTTP.EXPECT().Get(gomock.Any()).DoAndReturn(func(url string) (*http.Response, error) {
				patroniChecks++
				body := `{"state":"running","role":"replica","pending_restart":false}`
				if strings.HasSuffix(url, "/config") {
					body = `{"postgresql":{"parameters":{"max_connections":50}},"ttl":30,"loop_wait":10,"retry_timeout":10}`
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			}).AnyTimes()
			c.patroni = patroni.New(patroniLogger, mockHTTP)
			rotations := 0
			client.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
				rotations++
				if err := client.Tracker().Delete(v1.SchemeGroupVersion.WithResource("pods"), oldPod.Namespace, oldPod.Name); err != nil {
					return true, nil, err
				}
				if err := client.Tracker().Add(newPod); err != nil {
					return true, nil, err
				}
				updateTestPodState(t, c, oldPod, PodEventDelete)
				updateTestPodState(t, c, newPod, PodEventAdd)
				return true, nil, nil
			})
			if tt.failurePatchFails {
				client.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
					if strings.Contains(string(action.(k8stesting.PatchAction).GetPatch()), irsaAdmissionFailureAnnotation) {
						return true, nil, fmt.Errorf("failure flag patch denied")
					}
					return false, nil, nil
				})
			}
			resetFailed := false
			if tt.resetFailsOnce {
				client.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
					patch := string(action.(k8stesting.PatchAction).GetPatch())
					if !resetFailed && strings.Contains(patch, irsaAdmissionFailureAnnotation) && strings.Contains(patch, "null") {
						resetFailed = true
						return true, nil, fmt.Errorf("transient marker reset failure")
					}
					return false, nil, nil
				})
			}
			assert.NoError(t, c.syncPodServiceAccount())
			serviceAccount, err := client.CoreV1().ServiceAccounts("test").Get(context.TODO(), "postgres-pod", metav1.GetOptions{})
			assert.NoError(t, err)
			assert.Equal(t, tt.audience, serviceAccount.Annotations["eks.amazonaws.com/audience"])
			for attempt := 0; attempt < 3; attempt++ {
				checksBefore := patroniChecks
				err := c.syncStatefulSet()
				if tt.coolingReplica && !tt.deadPrimary {
					assert.ErrorContains(t, err, "postponing primary recreation")
				} else if tt.resetFailsOnce && attempt == 0 {
					assert.ErrorContains(t, err, "transient marker reset failure")
					assert.Empty(t, c.Statefulset.Spec.Template.Annotations["eks.amazonaws.com/skip-containers"], "template must remain unchanged until retry state is reset")
				} else if tt.conflictingOverride {
					assert.ErrorContains(t, err, "AWS_ROLE_ARN override conflicts with operator-managed IRSA")
				} else if tt.wantError && attempt == 0 {
					assert.ErrorContains(t, err, "IRSA")
				} else {
					assert.NoError(t, err)
				}
				if (tt.wantError && attempt > 0 && !tt.conflictingOverride) || tt.markedCooldown {
					assert.Greater(t, patroniChecks, checksBefore, "cooldown must not prevent Patroni reconciliation")
				}
			}
			assert.Equal(t, tt.wantRotations, rotations)
			if (tt.wantError && !tt.conflictingOverride) || tt.defaultedTemplate || tt.coolingReplica || (tt.markedCooldown && tt.role != "") {
				assert.True(t, c.irsaAdmissionPending, "broken admission must remain visible during cooldown")
			} else {
				assert.False(t, c.irsaAdmissionPending)
			}
			if tt.resetFailsOnce {
				assert.True(t, resetFailed)
			}
			if tt.correctiveSkip {
				corrected, err := client.CoreV1().Pods("test").Get(context.TODO(), oldPod.Name, metav1.GetOptions{})
				assert.NoError(t, err)
				assert.Empty(t, corrected.Annotations[irsaAdmissionFailureAnnotation])
				assert.Equal(t, "postgres", corrected.Annotations["eks.amazonaws.com/skip-containers"])
			}
			if tt.defaultedTemplate {
				admitted, err := client.CoreV1().Pods("test").Get(context.TODO(), oldPod.Name, metav1.GetOptions{})
				assert.NoError(t, err)
				assert.Equal(t, oldPod.Annotations[irsaAdmissionFailureAnnotation], admitted.Annotations[irsaAdmissionFailureAnnotation])
			}
			serviceAccountReads := 0
			for _, action := range client.Actions() {
				if action.GetVerb() == "get" && action.GetResource().Resource == "serviceaccounts" {
					serviceAccountReads++
				}
			}
			assert.Equal(t, 2, serviceAccountReads, "replacements must reuse the reconciled ServiceAccount audience")
			if tt.wantError && tt.wantRotations > 0 && !tt.failurePatchFails {
				admitted, err := client.CoreV1().Pods("test").Get(context.TODO(), oldPod.Name, metav1.GetOptions{})
				assert.NoError(t, err)
				failure, err := c.irsaFailureForPod(admitted)
				assert.NoError(t, err)
				assert.Equal(t, 1, failure.Attempts)
				restarted := New(cfg, kubeClient, pg, logger, record.NewFakeRecorder(100))
				assert.NoError(t, restarted.syncPodServiceAccount())
				restarted.patroni = c.patroni
				assert.NoError(t, restarted.syncStatefulSet())
				assert.Equal(t, tt.wantRotations, rotations)
			}
			serviceAccountUpdated := tt.oldRole == tt.role
			for _, action := range client.Actions() {
				if action.GetVerb() == "update" && action.GetResource().Resource == "serviceaccounts" {
					serviceAccountUpdated = true
				}
				if action.GetVerb() == "delete" && action.GetResource().Resource == "pods" {
					assert.True(t, serviceAccountUpdated, "ServiceAccount must be reconciled before rotation")
				}
			}
			if tt.defaultedTemplate {
				assert.NoError(t, c.Sync(c.Postgresql.DeepCopy()), "cooldown must not interrupt unrelated reconciliation")
				assert.Equal(t, acidv1.ClusterStatusSyncFailed, c.Status.PostgresClusterStatus, "cooldown must not report the cluster as running")
			}
		})
	}
}

func TestIRSADisabledIgnoresWebhookVariables(t *testing.T) {
	for _, tt := range []struct {
		name string
		env  []v1.EnvVar
	}{
		{name: "injected role and token", env: []v1.EnvVar{{Name: "AWS_ROLE_ARN", Value: "webhook-role"}, {Name: "AWS_WEB_IDENTITY_TOKEN_FILE", Value: "/webhook/token"}}},
		{name: "injected token only", env: []v1.EnvVar{{Name: "AWS_WEB_IDENTITY_TOKEN_FILE", Value: "/webhook/token"}}},
		{name: "injected value references", env: []v1.EnvVar{{Name: "AWS_ROLE_ARN", ValueFrom: &v1.EnvVarSource{}}, {Name: "AWS_WEB_IDENTITY_TOKEN_FILE", ValueFrom: &v1.EnvVarSource{}}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "postgres-0", Namespace: "test", UID: "uid", Annotations: map[string]string{irsaAdmissionFailureAnnotation: "stale-invalid-retry-state"}},
				Spec: v1.PodSpec{Containers: []v1.Container{{Name: constants.PostgresContainerName, Env: tt.env}}}}
			client := k8sfake.NewSimpleClientset(pod)
			c := New(Config{}, k8sutil.KubernetesClient{PodsGetter: client.CoreV1()}, acidv1.Postgresql{}, logger, record.NewFakeRecorder(10))
			c.Statefulset = &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Template: v1.PodTemplateSpec{Spec: v1.PodSpec{Containers: []v1.Container{{Name: constants.PostgresContainerName}}}}}}
			c.irsaAdmissionFailures.Store(pod.UID, irsaAdmissionFailure{Attempts: irsaAdmissionMaxAttempts, RetryAfter: time.Now().Add(time.Hour)})
			assert.NoError(t, c.podIRSAInjectionError(pod))
			stale, coolingDown, err := c.podsRequiringIRSARotation([]v1.Pod{*pod})
			assert.NoError(t, err)
			assert.Empty(t, stale)
			assert.Empty(t, coolingDown)
			failure, err := c.irsaFailureForPod(pod)
			assert.NoError(t, err)
			assert.Zero(t, failure.Attempts)
			assert.NoError(t, c.resetIRSAAdmissionFailures([]v1.Pod{*pod}))
			assert.NoError(t, c.verifyRecreatedPodIRSA(pod, irsaAdmissionMaxAttempts))
			assert.Empty(t, client.Actions(), "disabled IRSA checks must not mutate pods")
			assert.Equal(t, tt.env, pod.Spec.Containers[0].Env)
		})
	}
}

func TestIRSAAdmissionRetryPolicy(t *testing.T) {
	for _, tt := range []struct {
		name       string
		attempts   int
		retryAfter time.Time
		role       string
		wantStale  int
		anotherPod bool
	}{
		{name: "cooldown defers without blocking", attempts: 1, retryAfter: time.Now().Add(time.Minute), role: "configured"},
		{name: "cooldown does not block another stale pod", attempts: 1, retryAfter: time.Now().Add(time.Minute), role: "configured", anotherPod: true, wantStale: 1},
		{name: "cooldown expired", attempts: 1, retryAfter: time.Now().Add(-time.Minute), role: "configured", wantStale: 1},
		{name: "recovery probe after exhausted budget cooldown", attempts: irsaAdmissionMaxAttempts, retryAfter: time.Now().Add(-time.Minute), role: "configured", wantStale: 1},
		{name: "exhausted budget still cooling off", attempts: irsaAdmissionMaxAttempts, retryAfter: time.Now().Add(time.Minute), role: "configured"},
		{name: "disabled ignores failed admission", attempts: irsaAdmissionMaxAttempts, retryAfter: time.Now().Add(time.Minute)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "postgres", UID: "uid"}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "postgres"}}}}
			setTestPodIRSA(pod, "old")
			value, err := json.Marshal(irsaAdmissionFailure{Attempts: tt.attempts, RetryAfter: tt.retryAfter})
			assert.NoError(t, err)
			pod.Annotations = map[string]string{irsaAdmissionFailureAnnotation: string(value)}
			c := New(Config{OpConfig: config.Config{IRSARoleARN: tt.role}}, k8sutil.KubernetesClient{}, acidv1.Postgresql{}, logger, record.NewFakeRecorder(10))
			pods := []v1.Pod{*pod}
			if tt.anotherPod {
				ready := pod.DeepCopy()
				ready.Name = "another-pod"
				ready.UID = "another-uid"
				ready.Annotations = nil
				pods = append(pods, *ready)
			}
			stale, coolingDown, err := c.podsRequiringIRSARotation(pods)
			assert.NoError(t, err)
			assert.Len(t, stale, tt.wantStale)
			if tt.role != "" && tt.wantStale == 0 && tt.attempts > 0 && time.Now().Before(tt.retryAfter) {
				assert.Len(t, coolingDown, 1)
			}
		})
	}
}

func TestIRSAAdmissionRecoveryDelay(t *testing.T) {
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "postgres", Namespace: "test", UID: "uid"}, Spec: v1.PodSpec{Containers: []v1.Container{{Name: "postgres"}}}}
	setTestPodIRSA(pod, "old")
	client := k8sfake.NewSimpleClientset(pod)
	c := New(Config{OpConfig: config.Config{IRSARoleARN: "configured"}}, k8sutil.KubernetesClient{PodsGetter: client.CoreV1()}, acidv1.Postgresql{}, logger, record.NewFakeRecorder(10))
	before := time.Now()
	assert.ErrorContains(t, c.verifyRecreatedPodIRSA(pod, irsaAdmissionMaxAttempts-1), "IRSA admission attempt")
	admitted, err := client.CoreV1().Pods("test").Get(context.TODO(), "postgres", metav1.GetOptions{})
	assert.NoError(t, err)
	failure, err := c.irsaFailureForPod(admitted)
	assert.NoError(t, err)
	assert.Equal(t, irsaAdmissionMaxAttempts, failure.Attempts)
	assert.False(t, failure.RetryAfter.Before(before.Add(irsaAdmissionRecoveryDelay)))
}

func TestValidateIRSAEnvironmentOverrides(t *testing.T) {
	for _, tt := range []struct {
		name      string
		role      string
		env       v1.EnvVar
		skip      string
		init      bool
		wantError bool
	}{
		{name: "matching literal prevents injection", role: "configured", env: v1.EnvVar{Name: "AWS_ROLE_ARN", Value: "configured"}, wantError: true},
		{name: "token override prevents injection", role: "configured", env: v1.EnvVar{Name: "AWS_WEB_IDENTITY_TOKEN_FILE", Value: "/custom/token"}, wantError: true},
		{name: "conflicting literal", role: "configured", env: v1.EnvVar{Name: "AWS_ROLE_ARN", Value: "custom"}, wantError: true},
		{name: "unresolved secret", role: "configured", env: v1.EnvVar{Name: "AWS_ROLE_ARN", ValueFrom: &v1.EnvVarSource{SecretKeyRef: &v1.SecretKeySelector{Key: "role"}}}, wantError: true},
		{name: "skipped container", role: "configured", env: v1.EnvVar{Name: "AWS_ROLE_ARN", Value: "custom"}, skip: "custom"},
		{name: "init conflict", role: "configured", env: v1.EnvVar{Name: "AWS_ROLE_ARN", Value: "custom"}, init: true, wantError: true},
		{name: "skipped init", role: "configured", env: v1.EnvVar{Name: "AWS_ROLE_ARN", Value: "custom"}, init: true, skip: "custom"},
		{name: "IRSA disabled", env: v1.EnvVar{Name: "AWS_ROLE_ARN", Value: "custom"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &Cluster{Config: Config{OpConfig: config.Config{IRSARoleARN: tt.role}}}
			template := &v1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"eks.amazonaws.com/skip-containers": tt.skip}}}
			container := v1.Container{Name: "custom", Env: []v1.EnvVar{tt.env}}
			if tt.init {
				template.Spec.InitContainers = []v1.Container{container}
			} else {
				template.Spec.Containers = []v1.Container{container}
			}
			err := c.validateIRSAEnvironmentOverrides(template)
			if tt.wantError {
				assert.ErrorContains(t, err, "override conflicts with operator-managed IRSA")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestNodeMigrationRejectsFailedIRSAReplica(t *testing.T) {
	for _, missingToken := range []bool{false, true} {
		t.Run(fmt.Sprintf("missingToken=%t", missingToken), func(t *testing.T) {
			master := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cluster-0", Namespace: "test", Labels: map[string]string{"cluster-name": "cluster", "spilo-role": "master"}},
				Spec: v1.PodSpec{NodeName: "old-node", Containers: []v1.Container{{Name: "postgres"}}}, Status: v1.PodStatus{Phase: v1.PodRunning, PodIP: "192.0.2.1"}}
			setTestPodIRSA(master, "configured")
			replica := master.DeepCopy()
			replica.Name = "cluster-1"
			replica.Labels["spilo-role"] = "replica"
			if missingToken {
				replica.Spec.Volumes = nil
			} else {
				setTestPodIRSA(replica, "old")
			}
			client := k8sfake.NewSimpleClientset(master, replica, &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "old-node"}, Spec: v1.NodeSpec{Unschedulable: true}},
				&v1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "test", Annotations: map[string]string{constants.IRSAAnnotation: "configured"}}})
			c := New(Config{OpConfig: config.Config{IRSARoleARN: "configured", PodServiceAccountName: "shared", Resources: config.Resources{ClusterNameLabel: "cluster-name", PodRoleLabel: "spilo-role"}}},
				k8sutil.KubernetesClient{PodsGetter: client.CoreV1(), NodesGetter: client.CoreV1(), ServiceAccountsGetter: client.CoreV1()},
				acidv1.Postgresql{ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "test"}}, logger, record.NewFakeRecorder(20))
			replicas := int32(2)
			c.Statefulset = &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Replicas: &replicas}}
			c.patroni = patroni.New(patroniLogger, mocks.NewMockHTTPClient(gomock.NewController(t)))
			assert.ErrorContains(t, c.MigrateMasterPod(spec.NamespacedName{Name: master.Name, Namespace: "test"}), "no eligible switchover candidates")
			for _, action := range client.Actions() {
				assert.NotEqual(t, "delete", action.GetVerb(), "failed admission must not be promoted or deleted by migration")
			}
		})
	}
}

func TestMigrateSinglePod(t *testing.T) {
	for _, tt := range []struct {
		name             string
		newNode          string
		deleteError      error
		expectedError    string
		managedIRSA      bool
		staleAudience    bool
		replicaMigration bool
	}{
		{name: "relocated without switchover", newNode: "new-node"},
		{name: "deletion fails", deleteError: fmt.Errorf("delete failed"), expectedError: "delete failed"},
		{name: "pod remains on old node", newNode: "old-node", expectedError: "remained on the same node"},
		{name: "custom audience without cached account", newNode: "new-node", managedIRSA: true},
		{name: "custom audience replaces stale cached account", newNode: "new-node", managedIRSA: true, staleAudience: true},
		{name: "replica custom audience replaces stale cached account", newNode: "new-node", managedIRSA: true, staleAudience: true, replicaMigration: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			podName := spec.NamespacedName{Namespace: "default", Name: "acid-test-cluster-0"}
			oldPod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: podName.Name, Namespace: podName.Namespace, UID: "old", Labels: map[string]string{"spilo-role": "master"}},
				Spec:       v1.PodSpec{NodeName: "old-node"},
				Status:     v1.PodStatus{PodIP: "192.0.2.1"},
			}
			if tt.replicaMigration {
				oldPod.Labels["spilo-role"] = "replica"
			}
			if tt.managedIRSA {
				oldPod.Spec.Containers = []v1.Container{{Name: "postgres"}}
				setTestPodIRSA(oldPod, "configured")
				oldPod.Spec.Volumes[0].Projected.Sources[0].ServiceAccountToken.Audience = "custom-audience"
			}
			newPod := oldPod.DeepCopy()
			newPod.UID = "new"
			newPod.Spec.NodeName = tt.newNode
			newPod.Status.PodIP = "192.0.2.2"
			client := k8sfake.NewSimpleClientset(oldPod,
				&v1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "postgres-pod", Namespace: podName.Namespace, Annotations: map[string]string{
					"eks.amazonaws.com/role-arn": "configured", "eks.amazonaws.com/audience": "custom-audience",
				}}},
				&v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "old-node"}, Spec: v1.NodeSpec{Unschedulable: true}},
				&v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "new-node"}},
			)
			opConfig := config.Config{}
			if tt.managedIRSA {
				opConfig.IRSARoleARN = "configured"
				opConfig.PodServiceAccountName = "postgres-pod"
				opConfig.ClusterNameLabel = "cluster-name"
			}
			opConfig.PodRoleLabel = "spilo-role"
			opConfig.PodDeletionWaitTimeout = &metav1.Duration{Duration: time.Second}
			opConfig.PodLabelWaitTimeout = &metav1.Duration{Duration: time.Second}
			c := New(Config{OpConfig: opConfig, PodInformer: newTestPodInformer(t, oldPod)}, k8sutil.KubernetesClient{PodsGetter: client.CoreV1(), NodesGetter: client.CoreV1(), ServiceAccountsGetter: client.CoreV1()},
				acidv1.Postgresql{ObjectMeta: metav1.ObjectMeta{Name: "acid-test-cluster", Namespace: podName.Namespace}}, logger, record.NewFakeRecorder(2))
			replicas := int32(1)
			c.Statefulset = &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Replicas: &replicas}}
			if tt.staleAudience {
				c.podServiceAccount = &v1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"eks.amazonaws.com/audience": "stale-audience"}}}
			}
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
			var err error
			if tt.replicaMigration {
				err = c.MigrateReplicaPod(podName, "old-node")
			} else {
				err = c.MigrateMasterPod(podName)
			}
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
		subtest            string
		clusterJson        string
		patroniVersion     string
		syncModeEnabled    bool
		expectedCandidate  spec.NamespacedName
		expectedError      error
		eligibleCandidates []spec.NamespacedName
		enforceEligibility bool
	}{
		{
			subtest:            "ignore lower-lag ineligible Patroni member",
			clusterJson:        `{"members":[{"name":"excluded","role":"replica","state":"streaming","lag":0},{"name":"eligible","role":"replica","state":"streaming","lag":10}]}`,
			eligibleCandidates: []spec.NamespacedName{{Namespace: namespace, Name: "eligible"}},
			enforceEligibility: true,
			expectedCandidate:  spec.NamespacedName{Namespace: namespace, Name: "eligible"},
		},
		{
			subtest:            "reject empty eligibility list",
			enforceEligibility: true,
			expectedError:      fmt.Errorf("no eligible switchover candidates"),
		},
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

		var candidate spec.NamespacedName
		var err error
		if tt.enforceEligibility {
			candidate, err = cluster.getSwitchoverCandidate(mockMasterPod, tt.eligibleCandidates)
		} else {
			candidate, err = cluster.getSwitchoverCandidate(mockMasterPod)
		}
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

func TestPodIsEndOfLife(t *testing.T) {
	disruptedTaint := v1.Taint{Key: "karpenter.sh/disrupted", Effect: v1.TaintEffectNoSchedule}
	for _, tt := range []struct {
		name          string
		node          v1.Node
		unreadyTaints []string
		expected      bool
	}{
		{name: "schedulable node", node: v1.Node{}, expected: false},
		{name: "cordoned node", node: v1.Node{Spec: v1.NodeSpec{Unschedulable: true}}, expected: true},
		{name: "unready taint not configured", node: v1.Node{Spec: v1.NodeSpec{Taints: []v1.Taint{disruptedTaint}}}, expected: false},
		{name: "node with unready taint", node: v1.Node{Spec: v1.NodeSpec{Taints: []v1.Taint{disruptedTaint}}},
			unreadyTaints: []string{"karpenter.sh/disrupted"}, expected: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.node.Name = "node-1"
			client := k8sfake.NewSimpleClientset(&tt.node)
			opConfig := config.Config{}
			opConfig.NodeUnreadyTaints = tt.unreadyTaints
			c := New(Config{OpConfig: opConfig}, k8sutil.KubernetesClient{NodesGetter: client.CoreV1()},
				acidv1.Postgresql{}, logger, record.NewFakeRecorder(1))
			eol, err := c.podIsEndOfLife(&v1.Pod{Spec: v1.PodSpec{NodeName: "node-1"}})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if eol != tt.expected {
				t.Errorf("expected end-of-life %t, got %t", tt.expected, eol)
			}
		})
	}
}
