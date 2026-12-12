package httpapi

import (
	"net/http"
	"strings"

	m "github.com/StuHelper/stuhelper-services/moderation"
	"github.com/StuHelper/stuhelper-services/moderation/sdk"
)

func validOptionalHeaderKey(v string) bool {
	if len(v) > 128 || strings.TrimSpace(v) == "" {
		return false
	}
	for _, c := range v {
		if c < 32 || c > 126 {
			return false
		}
	}
	return true
}

func (h Handler) batchRoutes(mux *http.ServeMux) {
	for _, operation := range []string{"batch-preview", "batch"} {
		mux.HandleFunc("POST /api/v1/moderation/tasks/"+operation, func(w http.ResponseWriter, r *http.Request) {
			p, ok := h.principal(w, r)
			if !ok {
				return
			}
			var body sdk.BatchRequest
			if e := decode(w, r, &body); e != nil {
				respond(w, r, nil, e)
				return
			}
			in := m.BatchRequest{PreviewToken: body.PreviewToken, Items: make([]m.BatchItem, len(body.Items))}
			for i, item := range body.Items {
				in.Items[i] = m.BatchItem{ID: item.Id, Revision: item.Revision, Decision: decisionInput(item.Decision)}
			}
			if operation == "batch-preview" {
				if key := r.Header.Get("Idempotency-Key"); key != "" && !validOptionalHeaderKey(key) {
					respond(w, r, nil, m.ErrInput)
					return
				}
				v, e := h.Service.PreviewBatch(r.Context(), p, in)
				respond(w, r, v, e)
			} else {
				v, e := h.Service.DecideBatch(r.Context(), p, r.Header.Get("Idempotency-Key"), in)
				respond(w, r, v, e)
			}
		})
	}
}
