package cluster

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zalando/postgres-operator/v2/mocks"
	acidv1 "github.com/zalando/postgres-operator/v2/pkg/apis/acid.zalan.do/v1"
	fakeacidv1 "github.com/zalando/postgres-operator/v2/pkg/generated/clientset/versioned/fake"
	"github.com/zalando/postgres-operator/v2/pkg/util/config"
	"github.com/zalando/postgres-operator/v2/pkg/util/k8sutil"
	"github.com/zalando/postgres-operator/v2/pkg/util/patroni"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"
)

func jsonHTTPResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func newMajorUpgradeTestCluster(
	t *testing.T,
	annotations map[string]string,
	pods []*v1.Pod,
	httpResponder func(url string) (*http.Response, error),
) (*Cluster, *k8sfake.Clientset, *fakeacidv1.Clientset, *bytes.Buffer) {
	t.Helper()

	const (
		namespace   = "default"
		clusterName = "acid-test-cluster"
	)

	pg := &acidv1.Postgresql{
		ObjectMeta: metav1.ObjectMeta{
			Name:        clusterName,
			Namespace:   namespace,
			Annotations: annotations,
		},
		Spec: acidv1.PostgresSpec{
			TeamID: "acid",
			PostgresqlParam: acidv1.PostgresqlParam{
				PgVersion: "17",
			},
		},
	}

	opConfig := config.Config{
		Resources: config.Resources{
			ClusterNameLabel: "cluster-name",
			PodRoleLabel:     "spilo-role",
		},
		MajorVersionUpgradeMode: "manual",
		PatroniAPICheckInterval: &metav1.Duration{Duration: time.Millisecond},
		PatroniAPICheckTimeout:  &metav1.Duration{Duration: 10 * time.Millisecond},
	}

	logBuf := &bytes.Buffer{}
	testLogger := logrus.New()
	testLogger.SetOutput(logBuf)

	acidClientset := fakeacidv1.NewSimpleClientset(pg)
	podObjects := make([]runtime.Object, 0, len(pods))
	for _, pod := range pods {
		if pod.Namespace == "" {
			pod.Namespace = namespace
		}
		if pod.Labels == nil {
			pod.Labels = map[string]string{"cluster-name": clusterName}
		}
		podObjects = append(podObjects, pod)
	}
	kubeClientset := k8sfake.NewSimpleClientset(podObjects...)

	kubeClient := k8sutil.KubernetesClient{
		PodsGetter:        kubeClientset.CoreV1(),
		PostgresqlsGetter: acidClientset.AcidV1(),
	}

	c := New(
		Config{OpConfig: opConfig},
		kubeClient,
		*pg,
		testLogger.WithField("test", "majorversionupgrade"),
		record.NewFakeRecorder(4),
	)

	mockHTTPClient := mocks.NewMockHTTPClient(gomock.NewController(t))
	if httpResponder != nil {
		mockHTTPClient.EXPECT().Get(gomock.Any()).DoAndReturn(httpResponder).AnyTimes()
	}
	c.patroni = patroni.New(testLogger.WithField("test", "patroni"), mockHTTPClient)

	return c, kubeClientset, acidClientset, logBuf
}

func makeUpgradePod(name, ip string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels:    map[string]string{"cluster-name": "acid-test-cluster"},
		},
		Status: v1.PodStatus{PodIP: ip},
	}
}

func TestMajorVersionUpgradeGetMemberDataErrors(t *testing.T) {
	t.Run("all pods fail GetMemberData", func(t *testing.T) {
		pods := []*v1.Pod{
			makeUpgradePod("acid-test-cluster-0", "192.0.2.1"),
			makeUpgradePod("acid-test-cluster-1", "192.0.2.2"),
		}
		c, _, _, logs := newMajorUpgradeTestCluster(t, nil, pods, func(url string) (*http.Response, error) {
			return nil, fmt.Errorf("connection refused")
		})

		err := c.majorVersionUpgrade()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "could not get member data from Patroni API")
		assert.Contains(t, err.Error(), "pod acid-test-cluster-0")
		assert.Contains(t, err.Error(), "pod acid-test-cluster-1")
		assert.Contains(t, err.Error(), "connection refused")
		assert.Contains(t, logs.String(), "could not get member data from Patroni API")
		assert.NotContains(t, logs.String(), "no master in the cluster")
	})

	t.Run("primary fails GetMemberData while replica is healthy", func(t *testing.T) {
		pods := []*v1.Pod{
			makeUpgradePod("acid-test-cluster-0", "192.0.2.1"),
			makeUpgradePod("acid-test-cluster-1", "192.0.2.2"),
		}
		c, _, _, logs := newMajorUpgradeTestCluster(t, nil, pods, func(url string) (*http.Response, error) {
			if strings.HasPrefix(url, "http://192.0.2.1:") {
				return nil, fmt.Errorf("primary timeout")
			}
			return jsonHTTPResponse(`{"state":"running","role":"replica","server_version":160000,"patroni":{"version":"4.1.0"}}`), nil
		})

		err := c.majorVersionUpgrade()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "pod acid-test-cluster-0")
		assert.Contains(t, err.Error(), "primary timeout")
		assert.NotContains(t, logs.String(), "no master in the cluster")
	})

	t.Run("replica fails GetMemberData prevents upgrade when primary is older version", func(t *testing.T) {
		pods := []*v1.Pod{
			makeUpgradePod("acid-test-cluster-0", "192.0.2.1"),
			makeUpgradePod("acid-test-cluster-1", "192.0.2.2"),
		}
		c, kubeClient, _, logs := newMajorUpgradeTestCluster(t, nil, pods, func(url string) (*http.Response, error) {
			switch url {
			case "http://192.0.2.1:8008/patroni":
				return jsonHTTPResponse(`{"state":"running","role":"master","server_version":160000,"patroni":{"version":"4.1.0"}}`), nil
			case "http://192.0.2.1:8008/cluster":
				return jsonHTTPResponse(`{"members":[{"name":"acid-test-cluster-0","role":"leader","state":"running"},{"name":"acid-test-cluster-1","role":"replica","state":"streaming","lag":0}]}`), nil
			case "http://192.0.2.2:8008/patroni":
				return nil, fmt.Errorf("replica unreachable")
			default:
				return nil, fmt.Errorf("unexpected url: %s", url)
			}
		})

		err := c.majorVersionUpgrade()
		require.NoError(t, err)
		assert.Contains(t, logs.String(), "could not get member data from Patroni API for pod acid-test-cluster-1")
		for _, action := range kubeClient.Actions() {
			assert.False(t, action.GetVerb() == "patch" && action.GetResource().Resource == "pods",
				"expected no pod critical-operation patch when replica GetMemberData fails")
		}
	})

	t.Run("replica fails GetMemberData still sees up-to-date primary", func(t *testing.T) {
		pods := []*v1.Pod{
			makeUpgradePod("acid-test-cluster-0", "192.0.2.1"),
			makeUpgradePod("acid-test-cluster-1", "192.0.2.2"),
		}
		annotations := map[string]string{
			majorVersionUpgradeFailureAnnotation: "2026-01-01T00:00:00Z",
		}
		c, _, acidClient, logs := newMajorUpgradeTestCluster(t, annotations, pods, func(url string) (*http.Response, error) {
			if url == "http://192.0.2.1:8008/patroni" {
				return nil, fmt.Errorf("replica unreachable")
			}
			return jsonHTTPResponse(`{"state":"running","role":"master","server_version":170000,"patroni":{"version":"4.1.0"}}`), nil
		})

		err := c.majorVersionUpgrade()
		require.NoError(t, err)
		assert.Equal(t, 170000, c.currentMajorVersion)
		assert.Contains(t, logs.String(), "could not get member data from Patroni API for pod acid-test-cluster-0")
		assert.Contains(t, logs.String(), "recheck cluster version is already up to date")

		patchedPG := false
		for _, action := range acidClient.Actions() {
			if action.GetVerb() == "patch" && action.GetResource().Resource == "postgresqls" {
				patchedPG = true
			}
		}
		assert.True(t, patchedPG, "expected failure annotation removal patch on postgresql resource")
	})

	t.Run("standby leader skips cleanly even after earlier replica GetMemberData error", func(t *testing.T) {
		pods := []*v1.Pod{
			makeUpgradePod("acid-test-cluster-0", "192.0.2.1"),
			makeUpgradePod("acid-test-cluster-1", "192.0.2.2"),
		}
		c, _, _, logs := newMajorUpgradeTestCluster(t, nil, pods, func(url string) (*http.Response, error) {
			if url == "http://192.0.2.1:8008/patroni" {
				return nil, fmt.Errorf("standby replica unreachable")
			}
			return jsonHTTPResponse(`{"state":"running","role":"standby_leader","server_version":160000,"patroni":{"version":"4.1.0"}}`), nil
		})

		err := c.majorVersionUpgrade()
		require.NoError(t, err)
		assert.Contains(t, logs.String(), "skipping major version upgrade for default/acid-test-cluster standby cluster")
		assert.NotContains(t, logs.String(), "no master in the cluster")
	})

	t.Run("no master without GetMemberData error logs no master and returns nil", func(t *testing.T) {
		pods := []*v1.Pod{
			makeUpgradePod("acid-test-cluster-0", "192.0.2.1"),
		}
		c, _, _, logs := newMajorUpgradeTestCluster(t, nil, pods, func(url string) (*http.Response, error) {
			return jsonHTTPResponse(`{"state":"running","role":"replica","server_version":160000,"patroni":{"version":"4.1.0"}}`), nil
		})

		err := c.majorVersionUpgrade()
		require.NoError(t, err)
		assert.Contains(t, logs.String(), "no master in the cluster, skipping major version upgrade")
	})
}
