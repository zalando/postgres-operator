package cluster

import (
	"encoding/json"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	acidv1 "github.com/zalando/postgres-operator/v2/pkg/apis/acid.zalan.do/v1"
	"github.com/zalando/postgres-operator/v2/pkg/util/constants"
)

func TestSpiloRewindEnvironment(t *testing.T) {
	spec := &acidv1.PostgresSpec{
		TeamID: "myapp", NumberOfInstances: 1,
		Volume:    acidv1.Volume{Size: "1G"},
		Resources: &acidv1.Resources{},
	}
	sts, err := cl.generateStatefulSet(spec)
	require.NoError(t, err)
	require.Empty(t, sts.Spec.Template.Spec.Containers[0].Command)

	user := v1.EnvVar{Name: "PATRONI_REWIND_USERNAME", Value: "rewind_bot"}
	password := v1.EnvVar{
		Name: "PATRONI_REWIND_PASSWORD",
		ValueFrom: &v1.EnvVarSource{SecretKeyRef: &v1.SecretKeySelector{
			LocalObjectReference: v1.LocalObjectReference{Name: "rewind-credentials"},
			Key:                  "password",
		}},
	}
	for _, single := range []v1.EnvVar{user, password} {
		spec.Env = []v1.EnvVar{single}
		_, err = cl.generateStatefulSet(spec)
		require.ErrorContains(t, err, "must be configured together")
	}

	spec.Env = []v1.EnvVar{user, password}
	sts, err = cl.generateStatefulSet(spec)
	require.NoError(t, err)
	pg := sts.Spec.Template.Spec.Containers[0]
	require.Equal(t, constants.PostgresContainerName, pg.Name)
	require.Contains(t, pg.Env, user)
	require.Contains(t, pg.Env, password)
	require.Equal(t, []string{"python3", "-I", "-S", "-c", spiloRewindScript, "/bin/sh", "/launch.sh", "init"}, pg.Command)
	for _, env := range pg.Env {
		if env.Name == "SPILO_CONFIGURATION" {
			require.NotContains(t, env.Value, "rewind_bot")
			require.NotContains(t, env.Value, "PATRONI_REWIND_PASSWORD")
		}
	}

	// Existing clusters may already set both variables with no startup command.
	old := pg
	old.Command = nil
	roll, _ := cl.compareContainers("containers", []v1.Container{old}, []v1.Container{pg}, false, nil)
	require.True(t, roll)
}

func TestSpiloRewindStartup(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is required to exercise the Spilo startup command")
	}
	c := v1.Container{Env: []v1.EnvVar{{Name: "PATRONI_REWIND_USERNAME"}, {Name: "PATRONI_REWIND_PASSWORD"}}}
	require.NoError(t, configureSpiloRewind(&c))
	// Replace /launch.sh with a process that returns the merged test config.
	run := func(password string) ([]byte, error) {
		cmd := exec.Command(python, c.Command[1:5]...)
		cmd.Args = append(cmd.Args, python, "-I", "-S", "-c", "import os; print(os.environ['SPILO_CONFIGURATION'])")
		cmd.Env = []string{
			`SPILO_CONFIGURATION={"postgresql":{"authentication":{"replication":{"username":"standby"},"rewind":{"sslmode":"require"}}},"bootstrap":{"dcs":{"ttl":30}}}`,
			"PATRONI_REWIND_USERNAME=rewind_bot",
			"PATRONI_REWIND_PASSWORD=" + password,
		}
		return cmd.CombinedOutput()
	}
	password := "a\"b\\c\n$(PGUSER_SUPERUSER)<&>"
	output, err := run(password)
	require.NoError(t, err)
	var cfg spiloConfiguration
	require.NoError(t, json.Unmarshal(output, &cfg))
	require.Equal(t, map[string]interface{}{
		"replication": map[string]interface{}{"username": "standby"},
		"rewind":      map[string]interface{}{"username": "rewind_bot", "password": password, "sslmode": "require"},
	}, cfg.PgLocalConfiguration["authentication"])
	require.EqualValues(t, 30, cfg.Bootstrap.DCS.TTL)

	output, err = run("")
	require.Error(t, err)
	require.Contains(t, string(output), "must both be non-empty")
}
