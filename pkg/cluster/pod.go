package cluster

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	acidv1 "github.com/zalando/postgres-operator/v2/pkg/apis/acid.zalan.do/v1"
	"github.com/zalando/postgres-operator/v2/pkg/spec"
	"github.com/zalando/postgres-operator/v2/pkg/util"
	"github.com/zalando/postgres-operator/v2/pkg/util/k8sutil"
	"github.com/zalando/postgres-operator/v2/pkg/util/patroni"
	"github.com/zalando/postgres-operator/v2/pkg/util/retryutil"
)

func (c *Cluster) listPods() ([]v1.Pod, error) {
	listOptions := metav1.ListOptions{
		LabelSelector: c.labelsSet(false).String(),
	}

	pods, err := c.KubeClient.Pods(c.Namespace).List(context.TODO(), listOptions)
	if err != nil {
		return nil, fmt.Errorf("could not get list of pods: %v", err)
	}

	return pods.Items, nil
}

const irsaAdmissionFailureAnnotation = "zalando-postgres-operator-irsa-admission-failed"

const irsaAdmissionMaxAttempts = 3
const irsaAdmissionRetryDelay = time.Minute
const irsaAdmissionRecoveryDelay = 30 * time.Minute

type irsaAdmissionFailure struct {
	Attempts   int       `json:"attempts"`
	RetryAfter time.Time `json:"retryAfter"`
}

func (c *Cluster) irsaFailureForPod(pod *v1.Pod) (irsaAdmissionFailure, error) {
	if c.OpConfig.IRSARoleARN == "" {
		return irsaAdmissionFailure{}, nil
	}
	if cached, ok := c.irsaAdmissionFailures.Load(pod.UID); ok {
		return cached.(irsaAdmissionFailure), nil
	}
	value := pod.Annotations[irsaAdmissionFailureAnnotation]
	if value == "" {
		return irsaAdmissionFailure{}, nil
	}
	if value == "true" {
		return irsaAdmissionFailure{Attempts: 1, RetryAfter: pod.CreationTimestamp.Add(irsaAdmissionRetryDelay)}, nil
	}
	var failure irsaAdmissionFailure
	if err := json.Unmarshal([]byte(value), &failure); err != nil || failure.Attempts < 1 {
		return failure, fmt.Errorf("pod %q has invalid IRSA retry state; clear %s", pod.Name, irsaAdmissionFailureAnnotation)
	}
	return failure, nil
}

func (c *Cluster) resetIRSAAdmissionFailures(pods []v1.Pod) error {
	if c.OpConfig.IRSARoleARN == "" {
		return nil
	}
	patch, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{"annotations": map[string]interface{}{irsaAdmissionFailureAnnotation: nil}}})
	if err != nil {
		return err
	}
	for _, pod := range pods {
		if pod.Annotations[irsaAdmissionFailureAnnotation] != "" {
			if _, err := c.KubeClient.Pods(pod.Namespace).Patch(context.TODO(), pod.Name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
				return fmt.Errorf("could not reset IRSA retry state after pod-template correction: %w", err)
			}
		}
		c.irsaAdmissionFailures.Delete(pod.UID)
	}
	return nil
}

func irsaContainers(pod *v1.Pod) []v1.Container {
	skipped := make(map[string]bool)
	if names, err := csv.NewReader(strings.NewReader(pod.Annotations["eks.amazonaws.com/skip-containers"])).Read(); err == nil {
		for _, name := range names {
			skipped[name] = true
		}
	}
	containers := make([]v1.Container, 0)
	for _, group := range [][]v1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for _, container := range group {
			if !skipped[container.Name] {
				containers = append(containers, container)
			}
		}
	}
	return containers
}

func podIRSAInjectionError(pod *v1.Pod, roleARN, audience string) error {
	if roleARN == "" {
		return nil
	}
	for _, container := range irsaContainers(pod) {
		roleFound := false
		tokenPath := ""
		for _, env := range container.Env {
			if env.Name == "AWS_ROLE_ARN" {
				if env.ValueFrom != nil || env.Value != roleARN {
					return fmt.Errorf("pod %q container %q was admitted without the configured AWS_ROLE_ARN %q", pod.Name, container.Name, roleARN)
				}
				roleFound = true
			}
			if env.Name == "AWS_WEB_IDENTITY_TOKEN_FILE" && env.ValueFrom == nil {
				tokenPath = env.Value
			}
		}
		if !roleFound {
			return fmt.Errorf("pod %q container %q was admitted without the configured AWS_ROLE_ARN %q", pod.Name, container.Name, roleARN)
		}
		injected := false
		for _, mount := range container.VolumeMounts {
			for _, volume := range pod.Spec.Volumes {
				if volume.Name != mount.Name || volume.Projected == nil {
					continue
				}
				for _, source := range volume.Projected.Sources {
					if source.ServiceAccountToken != nil && source.ServiceAccountToken.Audience == audience &&
						path.Join(mount.MountPath, source.ServiceAccountToken.Path) == tokenPath {
						injected = true
					}
				}
			}
		}
		if !injected {
			return fmt.Errorf("pod %q container %q is missing the admitted IRSA token environment or projected token mount with audience %q", pod.Name, container.Name, audience)
		}
	}
	return nil
}

func (c *Cluster) expectedIRSAAudience() string {
	audience := "sts.amazonaws.com"
	if c.podServiceAccount != nil {
		if configured := c.podServiceAccount.Annotations["eks.amazonaws.com/audience"]; configured != "" {
			audience = configured
		}
	}
	return audience
}

func (c *Cluster) validateIRSAEnvironmentOverrides(template *v1.PodTemplateSpec) error {
	if c.OpConfig.IRSARoleARN == "" {
		return nil
	}
	pod := &v1.Pod{ObjectMeta: template.ObjectMeta, Spec: template.Spec}
	for _, container := range irsaContainers(pod) {
		for _, env := range container.Env {
			if env.Name == "AWS_ROLE_ARN" || env.Name == "AWS_WEB_IDENTITY_TOKEN_FILE" {
				return fmt.Errorf("container %q %s override conflicts with operator-managed IRSA: either web-identity variable prevents webhook env injection; remove the override or exclude the container with eks.amazonaws.com/skip-containers", container.Name, env.Name)
			}
		}
	}
	return nil
}

func (c *Cluster) podIRSAInjectionError(pod *v1.Pod) error {
	return podIRSAInjectionError(pod, c.OpConfig.IRSARoleARN, c.expectedIRSAAudience())
}

func (c *Cluster) podsRequiringIRSARotation(pods []v1.Pod) (stale, coolingDown []v1.Pod, err error) {
	stale = make([]v1.Pod, 0)
	coolingDown = make([]v1.Pod, 0)
	for _, pod := range pods {
		admissionErr := c.podIRSAInjectionError(&pod)
		if admissionErr != nil {
			failure, err := c.irsaFailureForPod(&pod)
			if err != nil {
			return nil, nil, err
			}
			if time.Now().Before(failure.RetryAfter) {
				c.logger.Warnf("%v; deferring IRSA rotation until %s", admissionErr, failure.RetryAfter.Format(time.RFC3339))
				coolingDown = append(coolingDown, pod)
				continue
			}
			stale = append(stale, pod)
		}
	}
	return stale, coolingDown, nil
}

func (c *Cluster) verifyRecreatedPodIRSA(pod *v1.Pod, attempts int) error {
	if err := c.podIRSAInjectionError(pod); err != nil {
		c.irsaAdmissionPending = true
		attempts = min(attempts+1, irsaAdmissionMaxAttempts)
		delay := irsaAdmissionRetryDelay
		if attempts >= irsaAdmissionMaxAttempts {
			delay = irsaAdmissionRecoveryDelay
		}
		failure := irsaAdmissionFailure{Attempts: attempts, RetryAfter: time.Now().Add(delay)}
		c.irsaAdmissionFailures.Store(pod.UID, failure)
		c.logger.Errorf("IRSA admission failed after pod recreation: %v", err)
		c.eventRecorder.Eventf(c.GetReference(), v1.EventTypeWarning, "IRSAAdmissionFailed", "%v", err)
		value, patchErr := json.Marshal(failure)
		var patch []byte
		if patchErr == nil {
			patch, patchErr = metaAnnotationsPatch(map[string]string{irsaAdmissionFailureAnnotation: string(value)})
		}
		if patchErr == nil {
			_, patchErr = c.KubeClient.Pods(pod.Namespace).Patch(context.TODO(), pod.Name, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
		}
		if patchErr != nil {
			return fmt.Errorf("%w; could not persist IRSA admission failure: %v", err, patchErr)
		}
		c.irsaAdmissionFailures.Delete(pod.UID)
		return fmt.Errorf("%w; IRSA admission attempt %d/%d failed; retry after %s", err, failure.Attempts, irsaAdmissionMaxAttempts, failure.RetryAfter.Format(time.RFC3339))
	}
	return nil
}

func (c *Cluster) getRolePods(role PostgresRole) ([]v1.Pod, error) {
	listOptions := metav1.ListOptions{
		LabelSelector: c.roleLabelsSet(false, role).String(),
	}

	pods, err := c.KubeClient.Pods(c.Namespace).List(context.TODO(), listOptions)
	if err != nil {
		return nil, fmt.Errorf("could not get list of pods: %v", err)
	}

	if role == Master && len(pods.Items) > 1 {
		return nil, fmt.Errorf("too many masters")
	}

	return pods.Items, nil
}

// getRollingUpdateAnnotationFromPod returns the value of the rollingUpdate annotation from the given pod
func (c *Cluster) getRollingUpdateAnnotationFromPod(pod *v1.Pod) string {
	return pod.GetAnnotations()[rollingUpdatePodAnnotationKey]
}

// markRollingUpdateForPod sets the indicator for the rolling update requirement
// in the Pod annotation.
func (c *Cluster) markRollingUpdateForPod(pod *v1.Pod, msg string) error {
	// exit early if rolling update annotation is already set to true
	if c.getRollingUpdateAnnotationFromPod(pod) == "true" {
		return nil
	}

	c.logger.Infof("mark rolling update annotation for %s: reason %s", pod.Name, msg)
	annotations := make(map[string]string)
	annotationValue := strconv.FormatBool(true)
	annotations[rollingUpdatePodAnnotationKey] = annotationValue

	patchData, err := metaAnnotationsPatch(annotations)
	if err != nil {
		return fmt.Errorf("could not form patch for pod's rolling update annotation: %v", err)
	}

	err = retryutil.Retry(1*time.Second, 5*time.Second,
		func() (bool, error) {
			_, err2 := c.KubeClient.Pods(pod.Namespace).Patch(
				context.TODO(),
				pod.Name,
				types.MergePatchType,
				[]byte(patchData),
				metav1.PatchOptions{},
				"")
			if err2 != nil {
				return false, err2
			}
			return true, nil
		})
	if err != nil {
		return fmt.Errorf("could not patch pod rolling update annotation %q: %v", patchData, err)
	}

	// reflect the patch locally, so callers inspecting the annotation right after marking see it
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	pod.Annotations[rollingUpdatePodAnnotationKey] = annotationValue

	return nil
}

func (c *Cluster) deletePods() error {
	c.logger.Debug("deleting pods")
	pods, err := c.listPods()
	if err != nil {
		return err
	}

	for _, obj := range pods {
		podName := util.NameFromMeta(obj.ObjectMeta)

		c.logger.Debugf("deleting pod %q", podName)
		if err := c.deletePod(podName); err != nil {
			c.logger.Errorf("could not delete pod %q: %v", podName, err)
		} else {
			c.logger.Infof("pod %q has been deleted", podName)
		}
	}
	if len(pods) > 0 {
		c.logger.Debug("pods have been deleted")
	} else {
		c.logger.Debug("no pods to delete")
	}

	return nil
}

func (c *Cluster) deletePod(podName spec.NamespacedName) error {
	c.setProcessName("deleting pod %q", podName)
	subscriber := c.registerPodSubscriber(podName)
	defer c.unregisterPodSubscriber(subscriber)

	ctx, cancel := context.WithTimeout(context.Background(), c.OpConfig.PodDeletionWaitTimeout.Duration)
	defer cancel()
	pods := c.KubeClient.Pods(podName.Namespace)
	pod, err := pods.Get(ctx, podName.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	options := c.deleteOptions
	options.Preconditions = &metav1.Preconditions{UID: &pod.UID}
	if pod.DeletionTimestamp == nil {
		if err := pods.Delete(ctx, podName.Name, options); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}

	return c.waitForPodDeletion(ctx, subscriber, pod.UID)
}

type podSubscription struct {
	name   spec.NamespacedName
	notify chan struct{}
}

func (c *Cluster) unregisterPodSubscriber(subscriber *podSubscription) {
	c.podSubscribersMu.Lock()
	defer c.podSubscribersMu.Unlock()

	delete(c.podSubscribers[subscriber.name], subscriber)
	if len(c.podSubscribers[subscriber.name]) == 0 {
		delete(c.podSubscribers, subscriber.name)
	}
}

func (c *Cluster) registerPodSubscriber(podName spec.NamespacedName) *podSubscription {
	c.logger.Debugf("subscribing to pod %q", podName)
	c.podSubscribersMu.Lock()
	defer c.podSubscribersMu.Unlock()

	subscriber := &podSubscription{name: podName, notify: make(chan struct{}, 1)}
	if c.podSubscribers[podName] == nil {
		c.podSubscribers[podName] = make(map[*podSubscription]struct{})
	}
	c.podSubscribers[podName][subscriber] = struct{}{}

	return subscriber
}

func (c *Cluster) movePodFromEndOfLifeNode(pod *v1.Pod) (*v1.Pod, error) {
	var (
		eol    bool
		err    error
		newPod *v1.Pod
	)
	podName := util.NameFromMeta(pod.ObjectMeta)

	if eol, err = c.podIsEndOfLife(pod); err != nil {
		return nil, fmt.Errorf("could not get node %q: %v", pod.Spec.NodeName, err)
	} else if !eol {
		c.logger.Infof("check failed: pod %q is already on a live node", podName)
		return pod, nil
	}

	c.setProcessName("moving pod %q out of end-of-life node %q", podName, pod.Spec.NodeName)
	c.logger.Infof("moving pod %q out of the end-of-life node %q", podName, pod.Spec.NodeName)

	if newPod, err = c.recreatePod(podName); err != nil {
		return nil, fmt.Errorf("could not move pod: %v", err)
	}

	if newPod.Spec.NodeName == pod.Spec.NodeName {
		return nil, fmt.Errorf("pod %q remained on the same node", podName)
	}

	if eol, err = c.podIsEndOfLife(newPod); err != nil {
		return nil, fmt.Errorf("could not get node %q: %v", pod.Spec.NodeName, err)
	} else if eol {
		c.logger.Warningf("pod %q moved to end-of-life node %q", podName, newPod.Spec.NodeName)
		return newPod, nil
	}

	c.logger.Infof("pod %q moved from node %q to node %q", podName, pod.Spec.NodeName, newPod.Spec.NodeName)

	return newPod, nil
}

// MigrateMasterPod migrates master pod via failover to a replica
func (c *Cluster) MigrateMasterPod(podName spec.NamespacedName) error {
	if c.OpConfig.IRSARoleARN != "" || (c.OpConfig.PodServiceAccountName != "" && c.KubeClient.ServiceAccountsGetter != nil) {
		if err := c.syncPodServiceAccount(); err != nil {
			return fmt.Errorf("could not reconcile pod ServiceAccount before node migration: %w", err)
		}
	}
	var (
		err error
		eol bool
	)

	oldMaster, err := c.KubeClient.Pods(podName.Namespace).Get(context.TODO(), podName.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("could not get master pod: %v", err)
	}

	c.logger.Infof("starting process to migrate master pod %q", podName)
	if eol, err = c.podIsEndOfLife(oldMaster); err != nil {
		return fmt.Errorf("could not get node %q: %v", oldMaster.Spec.NodeName, err)
	}
	if !eol {
		c.logger.Debug("no action needed: master pod is already on a live node")
		return nil
	}

	if role := PostgresRole(oldMaster.Labels[c.OpConfig.PodRoleLabel]); role != Master {
		c.logger.Warningf("no action needed: pod %q is not the master (anymore)", podName)
		return nil
	}
	// we must have a statefulset in the cluster for the migration to work
	if c.Statefulset == nil {
		var sset *appsv1.StatefulSet
		if sset, err = c.KubeClient.StatefulSets(c.Namespace).Get(
			context.TODO(),
			c.statefulSetName(),
			metav1.GetOptions{}); err != nil {
			return fmt.Errorf("could not retrieve cluster statefulset: %v", err)
		}
		c.Statefulset = sset
	}
	// we may not have a cached statefulset if the initial cluster sync has aborted, revert to the spec in that case
	masterCandidateName := podName
	var masterCandidatePod *v1.Pod
	if *c.Statefulset.Spec.Replicas > 1 {
		var eligible []spec.NamespacedName
		if c.OpConfig.IRSARoleARN != "" {
			var pods []v1.Pod
			pods, err = c.getRolePods(Replica)
			if err != nil {
				return err
			}
			for _, pod := range pods {
				if c.podIRSAInjectionError(&pod) == nil {
					eligible = append(eligible, util.NameFromMeta(pod.ObjectMeta))
				}
			}
			masterCandidateName, err = c.getSwitchoverCandidate(oldMaster, eligible)
		} else {
			masterCandidateName, err = c.getSwitchoverCandidate(oldMaster)
		}
		if err != nil {
			return fmt.Errorf("could not find suitable replica pod as candidate for failover: %v", err)
		}
		masterCandidatePod, err = c.KubeClient.Pods(masterCandidateName.Namespace).Get(context.TODO(), masterCandidateName.Name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("could not get master candidate pod: %v", err)
		}
	} else {
		c.logger.Warningf("migrating single pod cluster %q, this will cause downtime of the Postgres cluster until pod is back", c.clusterName())
	}

	// there are two cases for each postgres cluster that has its master pod on the node to migrate from:
	// - the cluster has some replicas - migrate one of those if necessary and failover to it
	// - there are no replicas - just terminate the master and wait until it respawns
	// in both cases the result is the new master up and running on a new node.

	if masterCandidatePod == nil {
		if _, err = c.movePodFromEndOfLifeNode(oldMaster); err != nil {
			return fmt.Errorf("could not move pod: %v", err)
		}
		return nil
	}

	if _, err = c.movePodFromEndOfLifeNode(masterCandidatePod); err != nil {
		return fmt.Errorf("could not move pod: %v", err)
	}

	scheduleSwitchover := false
	if !c.isInMaintenanceWindow(c.Spec.MaintenanceWindows) {
		c.logger.Infof("postponing switchover, not in maintenance window")
		scheduleSwitchover = true
	}
	err = retryutil.Retry(1*time.Minute, 5*time.Minute,
		func() (bool, error) {
			err := c.Switchover(oldMaster, masterCandidateName, scheduleSwitchover)
			if err != nil {
				c.logger.Errorf("could not switchover to pod %q: %v", masterCandidateName, err)
				return false, nil
			}
			return true, nil
		},
	)

	if err != nil {
		return fmt.Errorf("could not migrate master pod: %v", err)
	}

	return nil
}

// MigrateReplicaPod recreates pod on a new node
func (c *Cluster) MigrateReplicaPod(podName spec.NamespacedName, fromNodeName string) error {
	if c.OpConfig.IRSARoleARN != "" || (c.OpConfig.PodServiceAccountName != "" && c.KubeClient.ServiceAccountsGetter != nil) {
		if err := c.syncPodServiceAccount(); err != nil {
			return fmt.Errorf("could not reconcile pod ServiceAccount before node migration: %w", err)
		}
	}
	replicaPod, err := c.KubeClient.Pods(podName.Namespace).Get(context.TODO(), podName.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("could not get pod: %v", err)
	}

	c.logger.Infof("migrating replica pod %q to live node", podName)

	if replicaPod.Spec.NodeName != fromNodeName {
		c.logger.Infof("check failed: pod %q has already migrated to node %q", podName, replicaPod.Spec.NodeName)
		return nil
	}

	if role := PostgresRole(replicaPod.Labels[c.OpConfig.PodRoleLabel]); role != Replica {
		return fmt.Errorf("check failed: pod %q is not a replica", podName)
	}

	_, err = c.movePodFromEndOfLifeNode(replicaPod)
	if err != nil {
		return fmt.Errorf("could not move pod: %v", err)
	}

	return nil
}

func (c *Cluster) getPatroniConfig(pod *v1.Pod) (acidv1.Patroni, map[string]string, error) {
	var (
		patroniConfig acidv1.Patroni
		pgParameters  map[string]string
	)
	podName := util.NameFromMeta(pod.ObjectMeta)
	err := retryutil.Retry(c.OpConfig.PatroniAPICheckInterval.Duration, c.OpConfig.PatroniAPICheckTimeout.Duration,
		func() (bool, error) {
			var err error
			patroniConfig, pgParameters, err = c.patroni.GetConfig(pod)

			if err != nil {
				return false, err
			}
			return true, nil
		},
	)

	if err != nil {
		return acidv1.Patroni{}, nil, fmt.Errorf("could not get Postgres config from pod %s: %v", podName, err)
	}

	return patroniConfig, pgParameters, nil
}

func (c *Cluster) getPatroniMemberData(pod *v1.Pod) (patroni.MemberData, error) {
	var memberData patroni.MemberData
	var requestErr error
	err := retryutil.Retry(c.OpConfig.PatroniAPICheckInterval.Duration, c.OpConfig.PatroniAPICheckTimeout.Duration,
		func() (bool, error) {
			memberData, requestErr = c.patroni.GetMemberData(pod)
			return requestErr == nil, nil
		},
	)
	if err != nil {
		if requestErr != nil {
			return patroni.MemberData{}, fmt.Errorf("could not get member data: %w", errors.Join(err, requestErr))
		}
		return patroni.MemberData{}, fmt.Errorf("could not get member data: %w", err)
	}
	if memberData.State == "creating replica" {
		return patroni.MemberData{}, fmt.Errorf("replica currently being initialized")
	}

	return memberData, nil
}

const minPatroniVersionWithReplicationState = "3.0.4"

func (c *Cluster) getPatroniVersion(pod *v1.Pod) (*semver.Version, error) {
	memberData, err := c.getPatroniMemberData(pod)
	if err != nil {
		return nil, fmt.Errorf("could not get Patroni version: %w", err)
	}
	version, err := semver.NewVersion(memberData.Patroni.Version)
	if err != nil {
		return nil, fmt.Errorf("could not parse Patroni version %q: %w", memberData.Patroni.Version, err)
	}
	return version, nil
}

// podIsNotRunning returns true if a pod is known to be in a non-running state,
// e.g. stuck in CreateContainerConfigError, CrashLoopBackOff, ImagePullBackOff, etc.
// Pods with no status information are not considered non-running, as they may
// simply not have reported status yet.
func podIsNotRunning(pod *v1.Pod) bool {
	if pod.Status.Phase == "" {
		// No status reported yet — don't treat as non-running
		return false
	}
	if pod.Status.Phase != v1.PodRunning {
		return true
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Waiting != nil || cs.State.Terminated != nil {
			return true
		}
	}
	return false
}

// allPodsRunning returns true only if every pod in the list is in a healthy running state.
func (c *Cluster) allPodsRunning(pods []v1.Pod) bool {
	for i := range pods {
		if podIsNotRunning(&pods[i]) {
			return false
		}
	}
	return true
}

func (c *Cluster) recreatePod(podName spec.NamespacedName) (*v1.Pod, error) {
	var failure irsaAdmissionFailure
	if c.OpConfig.IRSARoleARN != "" {
		previous, err := c.KubeClient.Pods(podName.Namespace).Get(context.TODO(), podName.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("could not read IRSA retry state before pod recreation: %w", err)
		}
		failure, err = c.irsaFailureForPod(previous)
		if err != nil {
			return nil, err
		}
	}
	stopCh := make(chan struct{})
	subscriber := c.registerPodSubscriber(podName)
	defer c.unregisterPodSubscriber(subscriber)
	defer close(stopCh)

	ctx, cancel := context.WithTimeout(context.Background(), c.OpConfig.PodDeletionWaitTimeout.Duration)
	defer cancel()
	pods := c.KubeClient.Pods(podName.Namespace)
	oldPod, err := pods.Get(ctx, podName.Name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("could not get pod before recreation: %w", err)
	}
	var oldUID types.UID
	if err == nil {
		oldUID = oldPod.UID
		deleteOptions := c.deleteOptions
		deleteOptions.Preconditions = &metav1.Preconditions{UID: &oldUID}
		if oldPod.DeletionTimestamp == nil {
			err = pods.Delete(ctx, podName.Name, deleteOptions)
			if err != nil && !apierrors.IsNotFound(err) {
				return nil, fmt.Errorf("could not delete pod: %w", err)
			}
		}
		if err := c.waitForPodDeletion(ctx, subscriber, oldUID); err != nil {
			return nil, err
		}
	} else if c.PodInformer != nil {
		cachedPod, exists, err := c.PodInformer.GetStore().GetByKey(podName.String())
		if err != nil {
			return nil, fmt.Errorf("could not get cached pod before recreation: %w", err)
		}
		if exists {
			oldUID = cachedPod.(*v1.Pod).UID
		}
	}
	pod, err := c.waitForPodLabel(subscriber, stopCh, nil, oldUID)
	if err != nil {
		if admittedPod, getErr := c.KubeClient.Pods(podName.Namespace).Get(context.TODO(), podName.Name, metav1.GetOptions{}); getErr == nil {
			if admissionErr := c.verifyRecreatedPodIRSA(admittedPod, failure.Attempts); admissionErr != nil {
				return nil, admissionErr
			}
		}
		return nil, err
	}
	if err := c.verifyRecreatedPodIRSA(pod, failure.Attempts); err != nil {
		return nil, err
	}
	c.logger.Infof("pod %q has been recreated", podName)
	return pod, nil
}

func (c *Cluster) recreatePods(pods []v1.Pod, switchoverCandidates []spec.NamespacedName) error {
	c.setProcessName("starting to recreate pods")
	c.logger.Infof("there are %d pods in the cluster to recreate", len(pods))

	var (
		masterPod, newMasterPod *v1.Pod
	)
	replicas := switchoverCandidates

	for i, pod := range pods {
		role := PostgresRole(pod.Labels[c.OpConfig.PodRoleLabel])

		if role == Master {
			masterPod = &pods[i]
			continue
		}

		podName := util.NameFromMeta(pods[i].ObjectMeta)
		newPod, err := c.recreatePod(podName)
		if err != nil {
			return fmt.Errorf("could not recreate replica pod %q: %v", util.NameFromMeta(pod.ObjectMeta), err)
		}

		newRole := PostgresRole(newPod.Labels[c.OpConfig.PodRoleLabel])
		switch newRole {
		case Replica:
			replicas = append(replicas, util.NameFromMeta(pod.ObjectMeta))
		case Master:
			newMasterPod = newPod
		}
	}

	if masterPod != nil {
		masterPodName := util.NameFromMeta(masterPod.ObjectMeta)
		if newMasterPod == nil && len(replicas) == 0 && !podIsNotRunning(masterPod) {
			livePods, err := c.listPods()
			if err != nil {
				return err
			}
			for _, pod := range livePods {
				if PostgresRole(pod.Labels[c.OpConfig.PodRoleLabel]) == Replica {
					return fmt.Errorf("postponing primary recreation: replicas exist but none are eligible for switchover")
				}
			}
		}
		// switchover if
		// 1. we have not observed a new master pod when re-creating former replicas
		// 2. we know possible switchover targets even when no replicas were recreated
		// 3. the master pod is actually running (can't switchover a dead master)
		// 4. the logical replication slot(s) lag is below the configured threshold
		if newMasterPod == nil && len(replicas) > 0 && !podIsNotRunning(masterPod) {
			laggingSlots, err := c.getLaggingLogicalReplicationSlots(&masterPodName, logicalReplicationSlotLagThreshold)
			if err != nil {
				return fmt.Errorf("could not check logical replication slot lag: %w", err)
			}
			if laggingSlots != "" {
				return fmt.Errorf("postponing switchover, logical replication slot lag exceeds %d bytes (slot_name|lag_bytes): %s", logicalReplicationSlotLagThreshold, laggingSlots)
			}
			masterCandidate, err := c.getSwitchoverCandidate(masterPod, replicas)
			if err != nil {
				// do not recreate master now so it will keep the update annotation and switchover will be retried on next sync
				return fmt.Errorf("skipping switchover: %v", err)
			}
			if err := c.Switchover(masterPod, masterCandidate, false); err != nil {
				return fmt.Errorf("could not perform switch over: %v", err)
			}
		} else if newMasterPod == nil && len(replicas) == 0 {
			c.logger.Warningf("cannot perform switch over before re-creating the pod: no replicas")
		} else if podIsNotRunning(masterPod) {
			c.logger.Warningf("master pod %q is not running, skipping switchover and recreating directly", masterPodName)
		}
		c.logger.Infof("recreating old master pod %q", masterPodName)

		if _, err := c.recreatePod(masterPodName); err != nil {
			return fmt.Errorf("could not recreate old master pod %q: %v", masterPodName, err)
		}
	}

	return nil
}

func (c *Cluster) getSwitchoverCandidate(master *v1.Pod, eligibleCandidates ...[]spec.NamespacedName) (spec.NamespacedName, error) {
	eligible := make(map[string]bool)
	if len(eligibleCandidates) > 0 {
		for _, candidate := range eligibleCandidates[0] {
			if candidate.Namespace == master.Namespace {
				eligible[candidate.Name] = true
			}
		}
		if len(eligible) == 0 {
			return spec.NamespacedName{}, fmt.Errorf("no eligible switchover candidates")
		}
	}

	var members []patroni.ClusterMember
	candidates := make([]patroni.ClusterMember, 0)
	syncCandidates := make([]patroni.ClusterMember, 0)
	patroniVersion, err := c.getPatroniVersion(master)
	if err != nil {
		return spec.NamespacedName{}, err
	}
	streamingStateAvailable := patroniVersion.GreaterThanEqual(semver.MustParse(minPatroniVersionWithReplicationState))

	err = retryutil.Retry(c.OpConfig.PatroniAPICheckInterval.Duration, c.OpConfig.PatroniAPICheckTimeout.Duration,
		func() (bool, error) {
			var err error
			members, err = c.patroni.GetClusterMembers(master)
			if err != nil {
				return false, err
			}

			// Promoting a replica in archive recovery can lose WAL not yet archived by the primary.
			// Patroni 3.0.4 introduced detailed state; older versions report both cases as running.
			for _, member := range members {
				if len(eligibleCandidates) > 0 && !eligible[member.Name] {
					continue
				}
				if streamingStateAvailable && member.State != "streaming" ||
					!streamingStateAvailable && member.State != "running" {
					continue
				}
				if PostgresRole(member.Role) == SyncStandby {
					syncCandidates = append(syncCandidates, member)
				}
				if PostgresRole(member.Role) != Leader && PostgresRole(member.Role) != StandbyLeader {
					candidates = append(candidates, member)
				}
			}

			// if synchronous mode is enabled and no SyncStandy was found
			// return false for retry - cannot failover with no sync candidate
			if c.Spec.Patroni.SynchronousMode && len(syncCandidates) == 0 {
				c.logger.Warnf("no sync standby found - retrying fetching cluster members")
				return false, nil
			}

			// retry also in asynchronous mode when no replica candidate was found
			if !c.Spec.Patroni.SynchronousMode && len(candidates) == 0 {
				c.logger.Warnf("no replica candidate found - retrying fetching cluster members")
				return false, nil
			}

			return true, nil
		},
	)
	if err != nil {
		return spec.NamespacedName{}, fmt.Errorf("failed to get Patroni cluster members: %s", err)
	}

	// pick candidate with lowest lag
	if len(syncCandidates) > 0 {
		if !sortSwitchoverCandidates(syncCandidates) {
			c.logger.Infof("replay lag unavailable for one or more switchover candidates; falling back to legacy lag")
		}
		return spec.NamespacedName{Namespace: master.Namespace, Name: syncCandidates[0].Name}, nil
	}
	if len(candidates) > 0 {
		if !sortSwitchoverCandidates(candidates) {
			c.logger.Infof("replay lag unavailable for one or more switchover candidates; falling back to legacy lag")
		}
		return spec.NamespacedName{Namespace: master.Namespace, Name: candidates[0].Name}, nil
	}

	return spec.NamespacedName{}, fmt.Errorf("no switchover candidate found")
}

func sortSwitchoverCandidates(candidates []patroni.ClusterMember) bool {
	useReplayLag := true
	for _, candidate := range candidates {
		// Patroni may report replay lag as "unknown", represented by the max uint64 sentinel.
		if candidate.ReplayLag == nil || *candidate.ReplayLag == patroni.ReplicationLag(math.MaxUint64) {
			useReplayLag = false
			break
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		if useReplayLag {
			return *candidates[i].ReplayLag < *candidates[j].ReplayLag
		}
		return candidates[i].Lag < candidates[j].Lag
	})
	return useReplayLag
}

func (c *Cluster) podIsEndOfLife(pod *v1.Pod) (bool, error) {
	node, err := c.KubeClient.Nodes().Get(context.TODO(), pod.Spec.NodeName, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	return node.Spec.Unschedulable || !util.MapContains(node.Labels, c.OpConfig.NodeReadinessLabel) ||
		k8sutil.NodeHasAnyTaint(node, c.OpConfig.NodeUnreadyTaints), nil

}
