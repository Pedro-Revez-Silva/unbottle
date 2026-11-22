package api

import (
	"net/http"

	"github.com/Pedro-Revez-Silva/unbottle/server/internal/db"
)

const busyRetryAfterSeconds = 1

func errBusy() error {
	return errReason(http.StatusServiceUnavailable, "busy", map[string]any{"retryAfter": busyRetryAfterSeconds},
		"the database was too busy to take this write and nothing was saved; send the same request again (a save or sync with the same idempotency key) after %d second(s)", busyRetryAfterSeconds)
}

func retryable(fn func(http.ResponseWriter, *http.Request) error) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		err := fn(w, r)
		if db.IsBusy(err) {
			return errBusy()
		}
		return err
	}
}
