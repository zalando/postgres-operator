package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	acidv1 "github.com/zalando/postgres-operator/v2/pkg/apis/acid.zalan.do/v1"
)

func TestImportConfigurationFromCRDSpiloRunAsNonRoot(t *testing.T) {
	c := &Controller{}

	t.Run("unset option is not mapped", func(t *testing.T) {
		result := c.importConfigurationFromCRD(&acidv1.OperatorConfigurationData{})
		assert.Nil(t, result.SpiloRunAsNonRoot)
	})

	t.Run("set option is propagated", func(t *testing.T) {
		result := c.importConfigurationFromCRD(&acidv1.OperatorConfigurationData{
			Kubernetes: acidv1.KubernetesMetaConfiguration{
				SpiloRunAsNonRoot: func() *bool { v := true; return &v }(),
			},
		})
		assert.NotNil(t, result.SpiloRunAsNonRoot)
		assert.True(t, *result.SpiloRunAsNonRoot)
	})
}
