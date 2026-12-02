package daemon

import (
	"errors"
	"fmt"
	"io"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/config"
)

// Exit statuses of `sentineld -validate` and `sentinelctl validate`, a
// contract of 1.x (D9) that a package's upgrade check relies on (B-050).
const (
	ValidationValid   = 0
	ValidationRefused = 1
	// ValidationUndecided: the only problems are unset ${VARIABLE}
	// references (this environment may not be the service's), or the
	// result could not be written.
	ValidationUndecided = 3
)

// WriteValidation writes the outcome of Validate for an operator, as
// config.WriteDiagnostics does, then "configuration is valid" when there
// is no error, and returns its exit status. A result that cannot be
// written is undecided, never refused.
func WriteValidation(w io.Writer, cfg *config.Config, err error) int {
	if werr := config.WriteDiagnostics(w, cfg, err); werr != nil {
		return ValidationUndecided
	}
	var ve *config.ValidationError
	switch {
	case err == nil:
		if _, werr := fmt.Fprintln(w, "configuration is valid"); werr != nil {
			return ValidationUndecided
		}
		return ValidationValid
	case errors.As(err, &ve) && ve.OnlyUnsetVariables():
		return ValidationUndecided
	default:
		return ValidationRefused
	}
}
