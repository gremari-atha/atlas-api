package accountselection

import (
	"errors"
	"net/http"

	"atlas-api/internal/response"
)

// WriteGuardError is the legacy HTTP adapter for a failed capacity guard. A
// failed DB read is unknown availability, never evidence of a held conflict.
// Neither raw SQL errors nor checkout/AP identifiers belong in this response.
func WriteGuardError(w http.ResponseWriter, err error, message string) {
	if errors.Is(err, ErrReservedCapacity) {
		response.Error(w, http.StatusConflict, message)
		return
	}
	response.Error(w, http.StatusServiceUnavailable, "capacity unavailable")
}
