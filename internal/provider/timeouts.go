package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
)

// Default timeouts of every resource, used for whatever its `timeouts` block
// leaves unset. They are sized for the slowest operation any resource has, so
// that a new resource can use them as they are.
const (
	defaultCreateTimeout = 25 * time.Minute
	defaultReadTimeout   = 5 * time.Minute
	defaultUpdateTimeout = 15 * time.Minute
	defaultDeleteTimeout = 10 * time.Minute
)

// timeoutsBlock builds the `timeouts` block, which is the same for every
// resource. Only what the provider does with a half-created resource differs,
// and onCreateTimeout documents that.
func timeoutsBlock(ctx context.Context, onCreateTimeout string) schema.Block {
	describe := func(d time.Duration, extra string) string {
		return fmt.Sprintf("Duration such as `90s`, `45m` or `1h30m`. Defaults to `%s`.%s", shortDuration(d), extra)
	}
	return timeouts.Block(ctx, timeouts.Opts{
		Create:            true,
		Read:              true,
		Update:            true,
		Delete:            true,
		CreateDescription: describe(defaultCreateTimeout, " "+onCreateTimeout),
		ReadDescription:   describe(defaultReadTimeout, ""),
		UpdateDescription: describe(defaultUpdateTimeout, " A timed out update fails and leaves the resource in place."),
		DeleteDescription: describe(defaultDeleteTimeout, " A timed out delete fails and keeps the resource in state, so the next apply retries it. "+
			"Only takes effect once it has been applied, Terraform reads it from state."),
	})
}

// timeoutError is the cancellation cause of a context that ran out of its
// operation timeout. It tells such a context apart from a cancelled apply and
// from an HTTP client timeout, which both also surface as context errors.
type timeoutError struct {
	operation string
	timeout   time.Duration
}

func (e *timeoutError) Error() string {
	return fmt.Sprintf("%s timeout of %s reached", e.operation, shortDuration(e.timeout))
}

// shortDuration formats d without the zero units time.Duration appends, so
// 30m rather than 30m0s.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// withTimeout bounds ctx by the timeout of the named CRUD operation.
func withTimeout(ctx context.Context, operation string, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeoutCause(ctx, timeout, &timeoutError{operation: operation, timeout: timeout})
}

// timedOut reports whether ctx ended because its operation timeout was reached.
func timedOut(ctx context.Context) bool {
	var te *timeoutError
	return errors.As(context.Cause(ctx), &te)
}

// errDetail renders err for a diagnostic. A timeout that fires in the middle
// of an HTTP call surfaces as a bare "context deadline exceeded", so the
// timeout that caused it is named in front.
func errDetail(ctx context.Context, err error) string {
	if cause := context.Cause(ctx); timedOut(ctx) && !errors.Is(err, cause) {
		return fmt.Sprintf("%s: %s", cause, err)
	}
	return err.Error()
}
