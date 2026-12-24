package sandbox

import (
	"context"

	"github.com/garv2003/code-execution-engine/internal/models"
)

// Sandbox executes a job in an isolated environment and returns its result.
// DockerSandbox and NativeSandbox are the two implementations, selected at
// startup via the SANDBOX_BACKEND config value.
//
// Run enforces job.Timeout itself, counted from when the program starts, so
// pulling an image or creating a container does not use up the job's time. ctx
// bounds the whole call.
type Sandbox interface {
	Run(ctx context.Context, job *models.Job) (*models.ExecutionResult, error)
}
