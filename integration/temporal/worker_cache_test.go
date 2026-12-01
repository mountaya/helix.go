package temporal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.temporal.io/sdk/worker"
)

func TestSetWorkflowCacheSize(t *testing.T) {
	// The size is the process's: put back the SDK's own for the tests after this one.
	t.Cleanup(func() { worker.SetStickyWorkflowCacheSize(10_000) })

	assert.NoError(t, SetWorkflowCacheSize(1))
	assert.NoError(t, SetWorkflowCacheSize(500))

	for _, size := range []int{0, -1} {
		assert.ErrorContains(t, SetWorkflowCacheSize(size), "Must be at least 1", size)
	}
}
