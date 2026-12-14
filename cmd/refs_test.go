package cmd

import (
	"slices"
	"testing"

	"github.com/evcc-io/evcc/util/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollectCircuitRefsCustomYaml(t *testing.T) {
	t.Cleanup(func() { references.meter, references.tariff = nil, nil })

	require.NoError(t, collectCircuitRefs(slices.Values([]config.Named{
		{Type: "custom", Other: map[string]any{"yaml": "meter: db:3\ntariff: db:7\n"}},
		{Type: "template", Other: map[string]any{"tariff": "db:8"}},
	})))

	assert.Contains(t, references.meter, "db:3")
	assert.Subset(t, references.tariff, []string{"db:7", "db:8"})
}

// a broken custom circuit must not stop the other devices from loading
func TestCollectCircuitRefsInvalidYaml(t *testing.T) {
	t.Cleanup(func() { references.meter, references.tariff = nil, nil })

	require.NoError(t, collectCircuitRefs(slices.Values([]config.Named{
		{Type: "custom", Other: map[string]any{"yaml": "meter: [db:3\n"}},
		{Type: "template", Other: map[string]any{"tariff": "db:8"}},
	})))

	assert.Contains(t, references.tariff, "db:8")
}
