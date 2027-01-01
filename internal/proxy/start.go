package proxy

import "net/http"

func (h *Handler) startRun(*call) error {
	return fail(http.StatusNotImplemented, "not-implemented", "Starting runs is not supported yet.")
}
