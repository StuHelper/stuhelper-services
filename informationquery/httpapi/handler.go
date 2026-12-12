// Package httpapi accepts identity and delivery metadata from trusted middleware.
package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"

	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/transport"
	iq "github.com/StuHelper/stuhelper-services/informationquery"
)

type Identity func(*http.Request) (account.Principal, iq.Delivery, string)
type Handler struct {
	Service  *iq.Service
	Identity Identity
}

var allowedDomains = []string{"profiles", "verification", "catalog", "reviews", "resources", "billing", "groups"}
var allowedFields = []string{"identity", "document", "material", "refund_payee"}

const (
	maxJSONBodyBytes = 16 << 10
	// Twenty 256-code-point leads may each use 12 JSON bytes per code point.
	maxPreviewBodyBytes = 80 << 10
)

func decode(w http.ResponseWriter, r *http.Request, v any, limit int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		return &iq.ErrorDetail{Base: iq.ErrInvalid, Code: iq.ErrInvalid.Error(), Reason: "invalid_parameter"}
	}
	if d.Decode(new(any)) != io.EOF {
		return &iq.ErrorDetail{Base: iq.ErrInvalid, Code: iq.ErrInvalid.Error(), Reason: "invalid_parameter"}
	}
	return nil
}
func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	const settingsPath = "/api/v1/information-query/admin/settings"
	if r.URL.Path == settingsPath {
		h.serveSettings(w, r)
		return
	}
	const queryPath = "/api/v1/information-query/query"
	const userSearchPath = "/api/v1/information-query/users/search"
	const auditPath = "/api/v1/information-query/audit/query"
	const previewPath = "/api/v1/information-query/preview"
	const capabilitiesPath = "/api/v1/information-query/capabilities"
	if r.URL.Path != queryPath && r.URL.Path != auditPath && r.URL.Path != capabilitiesPath && r.URL.Path != previewPath && r.URL.Path != userSearchPath {
		writeCode(w, r, 404, "not_found")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeCode(w, r, 405, "method_not_allowed")
		return
	}
	if h.Service == nil || h.Identity == nil {
		write(w, r, nil, iq.ErrUnavailable)
		return
	}
	p, d, id := h.Identity(r)
	if !p.Valid() {
		write(w, r, nil, iq.ErrUnauthenticated)
		return
	}
	reject := h.Service.Reject
	if r.URL.Path == auditPath {
		reject = h.Service.RejectAudit
		if d.Channel != "admin" {
			write(w, r, nil, reject(r.Context(), p, id, d, &iq.ErrorDetail{Base: iq.ErrForbidden, Code: iq.ErrForbidden.Error(), Reason: "channel_forbidden"}))
			return
		}
	}
	if r.URL.Path == previewPath {
		reject = h.Service.RejectPreview
	}
	if r.URL.Path == userSearchPath {
		reject = h.Service.RejectUserSearch
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		if r.URL.Path == capabilitiesPath {
			writeCode(w, r, 415, "unsupported_media_type")
			return
		}
		if err = reject(r.Context(), p, id, d, iq.ErrInvalid); errors.Is(err, iq.ErrInvalid) {
			writeCode(w, r, 415, "unsupported_media_type")
		} else {
			write(w, r, nil, err)
		}
		return
	}
	var out any
	if r.URL.Path == userSearchPath {
		var q iq.UserSearchRequest
		if err = decode(w, r, &q, maxJSONBodyBytes); err == nil {
			out, err = h.Service.SearchUsers(r.Context(), p, id, d, q)
		} else {
			err = reject(r.Context(), p, id, d, err)
		}
		write(w, r, out, err)
		return
	}
	if r.URL.Path == previewPath {
		var q iq.BatchQuery
		if err = decode(w, r, &q, maxPreviewBodyBytes); err == nil {
			out, err = h.Service.Preview(r.Context(), p, id, d, q)
		} else {
			err = reject(r.Context(), p, id, d, err)
		}
		write(w, r, out, err)
		return
	}
	if r.URL.Path == capabilitiesPath {
		var q iq.CapabilitiesRequest
		if err = decode(w, r, &q, maxJSONBodyBytes); err == nil {
			out, err = h.Service.Capabilities(r.Context(), p, d, q)
			if err == nil && d.Channel == "admin" {
				w.Header().Set("StuHelper-Account-Key", p.Key())
			}
		}
		write(w, r, out, err)
		return
	}
	if r.URL.Path == auditPath {
		var f iq.AuditFilter
		if err = decode(w, r, &f, maxJSONBodyBytes); err == nil {
			out, err = h.Service.Audit(r.Context(), p, id, f)
		} else {
			err = reject(r.Context(), p, id, d, err)
		}
	} else {
		var q iq.Query
		if err = decode(w, r, &q, maxJSONBodyBytes); err == nil {
			out, err = h.Service.Query(r.Context(), p, id, d, q)
		} else {
			err = reject(r.Context(), p, id, d, err)
		}
	}
	write(w, r, out, err)
}
func (h Handler) serveSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPut {
		w.Header().Set("Allow", "GET, PUT")
		writeCode(w, r, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	if h.Service == nil || h.Identity == nil {
		write(w, r, nil, iq.ErrUnavailable)
		return
	}
	p, d, id := h.Identity(r)
	if !p.Valid() {
		write(w, r, nil, iq.ErrUnauthenticated)
		return
	}
	if r.Method == http.MethodGet {
		out, err := h.Service.ReadAdminSettings(r.Context(), p, d)
		if err != nil {
			write(w, r, nil, err)
			return
		}
		transport.RespondPrivateJSON(w, r, out)
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		writeCode(w, r, http.StatusUnsupportedMediaType, "unsupported_media_type")
		return
	}
	var q iq.SettingsUpdate
	if err := decode(w, r, &q, maxJSONBodyBytes); err != nil {
		write(w, r, nil, err)
		return
	}
	out, err := h.Service.ReplaceAdminSettings(r.Context(), p, id, d, r.Header.Get("Idempotency-Key"), q)
	write(w, r, out, err)
}

func writeCode(w http.ResponseWriter, r *http.Request, status int, code string) {
	transport.WriteProblemJSON(w, r, status, map[string]string{"code": code})
}
func write(w http.ResponseWriter, r *http.Request, out any, err error) {
	if err != nil {
		status := 503
		code := "unavailable"
		for _, e := range []struct {
			err    error
			status int
		}{{iq.ErrInvalid, 400}, {iq.ErrUnauthenticated, 401}, {iq.ErrForbidden, 403}, {iq.ErrConflict, 409}} {
			if errors.Is(err, e.err) {
				status = e.status
				code = e.err.Error()
			}
		}
		resp := iq.ErrorDetail{Code: code}
		var detail *iq.ErrorDetail
		if errors.As(err, &detail) && detail != nil {
			resp.Reason = detail.Reason
			if slices.Contains(allowedDomains, detail.Domain) {
				resp.Domain = detail.Domain
			}
			if slices.Contains(allowedFields, detail.Field) {
				resp.Field = detail.Field
			}
		}
		transport.WriteProblemJSON(w, r, status, resp)
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}
