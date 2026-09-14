package drivers

import restate "github.com/restatedev/sdk-go"

// ReplacementRequiredCode identifies a terminal driver error that can only be
// recovered by destroying and recreating the managed provider resource.
const ReplacementRequiredCode = 412

// ReplacementRequired marks an explicit immutable or create-only resource
// change as eligible for the orchestrator's --allow-replace workflow.
func ReplacementRequired(err error) error {
	return restate.TerminalError(err, ReplacementRequiredCode)
}

// IsReplacementRequired reports whether err explicitly authorizes automatic
// replacement. Ordinary conflicts, including ownership conflicts, remain 409.
func IsReplacementRequired(err error) bool {
	return restate.IsTerminalError(err) && restate.ErrorCode(err) == ReplacementRequiredCode
}
