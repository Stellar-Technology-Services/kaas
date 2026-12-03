// Package provision implements KaaS's built-in declarative convergence engine
// over native Go SSH. Every resource (apt, mise tools, files, systemd units,
// devbox/Nix, custom check/run steps) supports fast idempotent dry-run checking
// (`kaas check`) and apply (`kaas provision`) over one multiplexed SSH connection.
package provision

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/Stellar-Technology-Services/kaas/internal/guest"
)

// Status represents the outcome of one declarative provisioning step.
type Status string

const (
	StatusOK          Status = "ok"
	StatusChanged     Status = "changed"
	StatusWouldChange Status = "would_change"
	StatusFailed      Status = "failed"
)

// Step is one idempotent unit of guest state convergence.
type Step interface {
	Name() string
	// Check inspects current guest state without mutating it.
	// needsChange=false means the guest already matches desired state.
	Check(ctx context.Context, cl *guest.Client) (needsChange bool, detail string, err error)
	// Apply converges the guest to the desired state.
	Apply(ctx context.Context, cl *guest.Client, stdout, stderr io.Writer) (detail string, err error)
}

// StepResult is the structured recap of one step execution.
type StepResult struct {
	Name       string `json:"name"`
	Status     Status `json:"status"`
	Detail     string `json:"detail,omitempty"`
	DurationMs int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
}

// RunOptions controls execution of a provisioning plan.
type RunOptions struct {
	CheckOnly bool // dry-run: evaluate Check() only, never call Apply()
	Stdout    io.Writer
	Stderr    io.Writer
	OnStep    func(StepResult)
}

// Summary tallies step outcomes across a plan run.
type Summary struct {
	Results     []StepResult
	OK          int
	Changed     int
	WouldChange int
	Failed      int
}

// Run evaluates and (unless CheckOnly) converges steps sequentially over one
// shared SSH connection, returning structured results and stopping on first error.
func Run(ctx context.Context, cl *guest.Client, steps []Step, opts RunOptions) (Summary, error) {
	var sum Summary
	for _, step := range steps {
		start := time.Now()
		needsChange, detail, err := step.Check(ctx, cl)
		if err != nil {
			res := StepResult{
				Name:       step.Name(),
				Status:     StatusFailed,
				Detail:     detail,
				DurationMs: time.Since(start).Milliseconds(),
				Error:      err.Error(),
			}
			sum.Results = append(sum.Results, res)
			sum.Failed++
			if opts.OnStep != nil {
				opts.OnStep(res)
			}
			return sum, fmt.Errorf("step %q check: %w", step.Name(), err)
		}

		if !needsChange {
			res := StepResult{
				Name:       step.Name(),
				Status:     StatusOK,
				Detail:     detail,
				DurationMs: time.Since(start).Milliseconds(),
			}
			sum.Results = append(sum.Results, res)
			sum.OK++
			if opts.OnStep != nil {
				opts.OnStep(res)
			}
			continue
		}

		if opts.CheckOnly {
			res := StepResult{
				Name:       step.Name(),
				Status:     StatusWouldChange,
				Detail:     detail,
				DurationMs: time.Since(start).Milliseconds(),
			}
			sum.Results = append(sum.Results, res)
			sum.WouldChange++
			if opts.OnStep != nil {
				opts.OnStep(res)
			}
			continue
		}

		applyDetail, err := step.Apply(ctx, cl, opts.Stdout, opts.Stderr)
		if err != nil {
			res := StepResult{
				Name:       step.Name(),
				Status:     StatusFailed,
				Detail:     detail,
				DurationMs: time.Since(start).Milliseconds(),
				Error:      err.Error(),
			}
			sum.Results = append(sum.Results, res)
			sum.Failed++
			if opts.OnStep != nil {
				opts.OnStep(res)
			}
			return sum, fmt.Errorf("step %q apply: %w", step.Name(), err)
		}
		if applyDetail == "" {
			applyDetail = detail
		}
		res := StepResult{
			Name:       step.Name(),
			Status:     StatusChanged,
			Detail:     applyDetail,
			DurationMs: time.Since(start).Milliseconds(),
		}
		sum.Results = append(sum.Results, res)
		sum.Changed++
		if opts.OnStep != nil {
			opts.OnStep(res)
		}
	}
	return sum, nil
}
