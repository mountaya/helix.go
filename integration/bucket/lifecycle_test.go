package bucket

import (
	"io"
	"testing"

	"github.com/mountaya/helix.go/integration"

	"github.com/stretchr/testify/assert"
)

// TestReturnedHandleCarriesNoLifecycle pins the invariant: what Connect hands back
// must not implement integration.Dependency, so that no type assertion can reach
// Close or CheckHealth, nor io.Closer, which what Open hands back implements. The
// Service owns the connection's lifecycle.
//
// If this fails, someone moved the lifecycle methods back onto the type the caller
// holds, and `db.(integration.Dependency).Close(ctx)` compiles again.
func TestReturnedHandleCarriesNoLifecycle(t *testing.T) {
	var handle any = (*connection)(nil)

	_, isDependency := handle.(integration.Dependency)
	assert.False(t, isDependency,
		"the value handed to a caller must not implement integration.Dependency")

	_, isCloser := handle.(io.Closer)
	assert.False(t, isCloser, "the value Connect hands to a caller must not implement io.Closer")

	// The adapter, which is what actually gets registered, does implement it.
	var registered any = dependency{}
	_, isDependency = registered.(integration.Dependency)
	assert.True(t, isDependency)
}

// TestOwnedHandleIsNoDependency pins the other side: what Open hands back is
// closed by its caller alone, and is no integration.Dependency, which a Service
// could be handed to close it and to probe it for its readiness.
func TestOwnedHandleIsNoDependency(t *testing.T) {
	var handle any = owned{}

	_, isCloser := handle.(io.Closer)
	assert.True(t, isCloser)

	_, isDependency := handle.(integration.Dependency)
	assert.False(t, isDependency, "the value Open hands to a caller must not implement integration.Dependency")
}
