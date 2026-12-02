package provider

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/helpers/validatordiag"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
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

// maxTimeout is the longest timeout the `timeouts` block accepts.
const maxTimeout = 300 * time.Minute

// wholeMinutes is the only form a timeout may take, e.g. "45m".
var wholeMinutes = regexp.MustCompile(`^[1-9][0-9]{0,2}m$`)

// minutesValidator accepts whole minutes from 1m to maxTimeout. Anything it
// lets through must also parse wherever it is read back from state, or every
// later Read and Delete of the resource would fail on it.
type minutesValidator struct{}

func (minutesValidator) Description(context.Context) string {
	return fmt.Sprintf("must be a whole number of minutes from `1m` to `%s`, such as `45m`", shortDuration(maxTimeout))
}

func (v minutesValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v minutesValidator) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	value := req.ConfigValue.ValueString()
	if wholeMinutes.MatchString(value) {
		if d, err := time.ParseDuration(value); err == nil && d <= maxTimeout {
			return
		}
	}
	resp.Diagnostics.Append(validatordiag.InvalidAttributeValueMatchDiagnostic(req.Path, v.Description(ctx), value))
}

// timeoutsBlock builds the `timeouts` block with an attribute for each of the
// given operations, out of "create", "read", "update" and "delete". A resource
// only lists the operations it applies a timeout to, so that the block offers
// nothing that would have no effect. An attribute is the same on every
// resource that has it. A timed out operation always fails and leaves what
// exists in state, the provider never removes a resource on its own.
//
// The block is built here rather than with timeouts.Block, which accepts any
// Go duration, to restrict the values to minutes. It keeps the library's type,
// so models still read it with timeouts.Value.
func timeoutsBlock(operations ...string) schema.Block {
	attribute := func(d time.Duration, onTimeout string) schema.Attribute {
		return schema.StringAttribute{
			Optional: true,
			MarkdownDescription: fmt.Sprintf("Whole number of minutes from `1m` to `%s`, such as `45m` or `90m`; other units are not accepted. "+
				"Defaults to `%s`. %s", shortDuration(maxTimeout), shortDuration(d), onTimeout),
			Validators: []validator.String{minutesValidator{}},
		}
	}
	// Read and Delete have no plan to take the block from.
	const fromState = " Only takes effect once it has been applied, Terraform reads it from state."
	attributes := map[string]schema.Attribute{
		"create": attribute(defaultCreateTimeout, "Bounds the waiting for the resource to become ready, the request that creates it is never cut off. "+
			"A timed out create fails and keeps what was created in state as tainted, "+
			"so the next apply replaces it and a destroy removes it. Until then it stays provisioned."),
		"read":   attribute(defaultReadTimeout, "A timed out read fails and leaves the state unchanged."+fromState),
		"update": attribute(defaultUpdateTimeout, "A timed out update fails and leaves the resource in place."),
		"delete": attribute(defaultDeleteTimeout, "A timed out delete fails and keeps the resource in state, so the next apply retries it."+fromState),
	}
	maps.DeleteFunc(attributes, func(operation string, _ schema.Attribute) bool {
		return !slices.Contains(operations, operation)
	})
	attrTypes := map[string]attr.Type{}
	for name := range attributes {
		attrTypes[name] = types.StringType
	}
	return schema.SingleNestedBlock{
		Attributes: attributes,
		CustomType: timeouts.Type{ObjectType: types.ObjectType{AttrTypes: attrTypes}},
	}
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

// shortDuration formats d the way the block takes it, 90m rather than
// 1h30m0s. Timeouts are whole minutes, anything else is printed as Go does.
func shortDuration(d time.Duration) string {
	if d%time.Minute != 0 {
		return d.String()
	}
	return fmt.Sprintf("%dm", d/time.Minute)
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
