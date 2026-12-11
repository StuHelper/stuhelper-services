package httpapi

import (
	"encoding/json"
	"errors"
	"github.com/StuHelper/stuhelper-platform/transport"
	f "github.com/StuHelper/stuhelper-services/favorites"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type Handler struct {
	Service      *f.Service
	Authenticate func(*http.Request) (string, error)
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if h.Service == nil || h.Authenticate == nil {
		failure(w, f.ErrUnavailable)
		return
	}
	owner, e := h.Authenticate(r)
	if e != nil {
		failure(w, e)
		return
	}
	if owner == "" {
		failure(w, f.ErrUnauthenticated)
		return
	}
	escaped := r.URL.EscapedPath()
	if !strings.HasPrefix(r.URL.Path, "/api/v1/favorites/") || !strings.HasPrefix(escaped, "/api/v1/favorites/") {
		failure(w, f.ErrNotFound)
		return
	}
	rawParts := strings.Split(strings.TrimPrefix(escaped, "/api/v1/favorites/"), "/")
	parts := make([]string, len(rawParts))
	for i, p := range rawParts {
		unescaped, err := url.PathUnescape(p)
		if err != nil {
			failure(w, f.ErrInput)
			return
		}
		parts[i] = unescaped
	}
	if len(r.Header.Values("Idempotency-Key")) > 1 {
		failure(w, f.ErrInput)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	ctx := r.Context()
	var out any
	if r.Method == http.MethodGet && len(parts) == 1 {
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			failure(w, f.ErrInput)
			return
		}
		limit := 30
		if parts[0] == "export" {
			limit = 200
		}
		if q.Has("limit") {
			if len(q["limit"]) != 1 {
				failure(w, f.ErrInput)
				return
			}
			limit, e = strconv.Atoi(q.Get("limit"))
			if e != nil {
				failure(w, f.ErrInput)
				return
			}
		}
		switch parts[0] {
		case "folders":
			if !singleQuery(q, "after", "limit") {
				failure(w, f.ErrInput)
				return
			}
			after := q.Get("after")
			if after == "" && limit >= 1 && limit <= 100 {
				rev, okRev, revErr := h.Service.OwnerRevision(ctx, owner)
				if revErr != nil {
					failure(w, revErr)
					return
				}
				if okRev && rev != "" {
					if err := transport.RespondConditionalRevision(w, r, r.URL.Path+"\x00"+owner+"\x00"+r.URL.RawQuery, rev, false, func() (any, error) {
						return h.Service.ListFolders(ctx, owner, after, limit)
					}); err != nil {
						failure(w, err)
					}
					return
				}
				page, listErr := h.Service.ListFolders(ctx, owner, after, limit)
				if listErr != nil {
					failure(w, listErr)
					return
				}
				if postRev, okPost, postErr := h.Service.OwnerRevision(ctx, owner); postErr == nil && okPost && postRev != "" {
					if err := transport.RespondConditionalRevision(w, r, r.URL.Path+"\x00"+owner+"\x00"+r.URL.RawQuery, postRev, false, func() (any, error) {
						return page, nil
					}); err != nil {
						failure(w, err)
					}
					return
				}
				out = page
				break
			}
			out, e = h.Service.ListFolders(ctx, owner, after, limit)
		case "items":
			if !singleQuery(q, "after", "limit", "kind", "folder_id", "q", "sort") {
				failure(w, f.ErrInput)
				return
			}
			if len(q.Get("target_ids")) > 80100 {
				failure(w, f.ErrInput)
				return
			}
			targets, ok := parseTargetIDs(r.URL.RawQuery)
			if !ok {
				failure(w, f.ErrInput)
				return
			}
			filter := f.Filter{TargetIDs: targets, After: q.Get("after"), Limit: limit, FolderID: q.Get("folder_id"), Kind: q.Get("kind"), Query: q.Get("q"), Sort: q.Get("sort")}
			if filter.After == "" && filter.Limit >= 1 && filter.Limit <= 100 && filter.FolderID == "" && len(filter.TargetIDs) == 0 && (filter.Kind == "" || filter.Kind == "course" || filter.Kind == "teacher" || filter.Kind == "resource") && (filter.Sort == "" || filter.Sort == "newest" || filter.Sort == "name") && filter.Query == "" {
				rev, okRev, revErr := h.Service.OwnerRevision(ctx, owner)
				if revErr != nil {
					failure(w, revErr)
					return
				}
				if okRev && rev != "" {
					if err := transport.RespondConditionalRevision(w, r, r.URL.Path+"\x00"+owner+"\x00"+r.URL.RawQuery, rev, false, func() (any, error) {
						return h.Service.List(ctx, owner, filter)
					}); err != nil {
						failure(w, err)
					}
					return
				}
				page, listErr := h.Service.List(ctx, owner, filter)
				if listErr != nil {
					failure(w, listErr)
					return
				}
				if postRev, okPost, postErr := h.Service.OwnerRevision(ctx, owner); postErr == nil && okPost && postRev != "" {
					if err := transport.RespondConditionalRevision(w, r, r.URL.Path+"\x00"+owner+"\x00"+r.URL.RawQuery, postRev, false, func() (any, error) {
						return page, nil
					}); err != nil {
						failure(w, err)
					}
					return
				}
				out = page
				break
			}
			out, e = h.Service.List(ctx, owner, filter)
		case "export":
			if !singleQuery(q, "folder_id", "kind", "after", "limit") {
				failure(w, f.ErrInput)
				return
			}
			out, e = h.Service.Export(ctx, owner, f.ExportFilter{FolderID: q.Get("folder_id"), Kind: q.Get("kind"), After: q.Get("after"), Limit: limit})
		default:
			e = f.ErrNotFound
		}
	} else if r.Method == http.MethodPost {
		switch {
		case len(parts) == 1 && parts[0] == "folders":
			var in struct {
				Name string `json:"name"`
			}
			if decode(w, r, &in) != nil {
				return
			}
			out, e = h.Service.CreateFolder(ctx, owner, key, in.Name)
		case len(parts) == 1 && parts[0] == "items":
			var in f.Add
			if decode(w, r, &in) != nil {
				return
			}
			out, e = h.Service.Add(ctx, owner, key, in)
		case len(parts) == 3 && parts[0] == "folders" && parts[2] == "rename":
			var in struct {
				Name     *string `json:"name"`
				Revision int64   `json:"revision"`
			}
			if decode(w, r, &in) != nil {
				return
			}
			if in.Name == nil {
				failure(w, f.ErrInput)
				return
			}
			out, e = h.Service.RenameFolder(ctx, owner, key, parts[1], f.Rename{Name: *in.Name, Revision: in.Revision})
		case len(parts) == 3 && parts[0] == "folders" && parts[2] == "delete":
			var in struct {
				Revision int64 `json:"revision"`
			}
			if decode(w, r, &in) != nil {
				return
			}
			out, e = h.Service.DeleteFolder(ctx, owner, key, parts[1], in.Revision)
		case len(parts) == 2 && parts[0] == "items" && parts[1] == "batch-move":
			var in f.BatchMove
			if decode(w, r, &in) != nil {
				return
			}
			out, e = h.Service.BatchMove(ctx, owner, key, in)
		case len(parts) == 2 && parts[0] == "items" && parts[1] == "batch-remove":
			var in f.BatchRemove
			if decode(w, r, &in) != nil {
				return
			}
			out, e = h.Service.BatchRemove(ctx, owner, key, in)
		case len(parts) == 3 && parts[0] == "items" && parts[2] == "move":
			var in f.Move
			if decode(w, r, &in) != nil {
				return
			}
			out, e = h.Service.Move(ctx, owner, key, parts[1], in)
		case len(parts) == 3 && parts[0] == "items" && parts[2] == "remove":
			var in struct {
				Revision int64 `json:"revision"`
			}
			if decode(w, r, &in) != nil {
				return
			}
			out, e = h.Service.Remove(ctx, owner, key, parts[1], in.Revision)
		case len(parts) == 2 && parts[0] == "targets" && parts[1] == "set":
			var in f.Add
			if decode(w, r, &in) != nil {
				return
			}
			out, e = h.Service.SetTarget(ctx, owner, key, in)
		case len(parts) == 2 && parts[0] == "targets" && parts[1] == "remove":
			var in f.Target
			if decode(w, r, &in) != nil {
				return
			}
			out, e = h.Service.RemoveTarget(ctx, owner, key, in)
		case len(parts) == 3 && parts[0] == "items" && parts[2] == "refresh":
			if decodeEmpty(w, r) != nil {
				return
			}
			out, e = h.Service.Refresh(ctx, owner, key, parts[1])
		default:
			e = f.ErrNotFound
		}
	} else {
		e = f.ErrNotFound
	}
	if e != nil {
		failure(w, e)
		return
	}
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(out)
}
func singleQuery(q url.Values, names ...string) bool {
	for _, name := range names {
		if len(q[name]) > 1 {
			return false
		}
	}
	return true
}
func parseTargetIDs(rawQuery string) ([]string, bool) {
	var raw string
	found := false
	for rawQuery != "" {
		var pair string
		pair, rawQuery, _ = strings.Cut(rawQuery, "&")
		if pair == "" {
			continue
		}
		k, v, _ := strings.Cut(pair, "=")
		key, err := url.QueryUnescape(k)
		if err != nil {
			return nil, false
		}
		if key != "target_ids" {
			continue
		}
		if found || len(v) > 3*80100 {
			return nil, false
		}
		found = true
		raw = v
	}
	if !found {
		return nil, true
	}
	parts := strings.SplitN(raw, ",", 101)
	if len(parts) > 100 {
		return nil, false
	}
	out := make([]string, len(parts))
	for i, item := range parts {
		unescaped, err := url.QueryUnescape(item)
		if err != nil {
			return nil, false
		}
		out[i] = unescaped
	}
	return out, true
}
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	if len(r.Header.Values("Content-Type")) > 1 {
		failure(w, f.ErrInput)
		return f.ErrInput
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		failure(w, f.ErrInput)
		return f.ErrInput
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 131072))
	decoder.DisallowUnknownFields()
	e := decoder.Decode(v)
	if e == nil {
		var extra any
		if decoder.Decode(&extra) != io.EOF {
			e = f.ErrInput
		}
	}
	if e != nil {
		failure(w, f.ErrInput)
	}
	return e
}
func decodeEmpty(w http.ResponseWriter, r *http.Request) error {
	if r.Body == nil {
		return nil
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	decoder.DisallowUnknownFields()
	var empty struct{}
	e := decoder.Decode(&empty)
	if e == io.EOF {
		return nil
	}
	if e == nil {
		var extra any
		if decoder.Decode(&extra) != io.EOF {
			e = f.ErrInput
		}
	}
	if e != nil {
		failure(w, f.ErrInput)
	}
	return e
}
func failure(w http.ResponseWriter, e error) {
	code, status := "unavailable", http.StatusServiceUnavailable
	switch {
	case errors.Is(e, f.ErrInput):
		code, status = "invalid_input", 400
	case errors.Is(e, f.ErrUnauthenticated):
		code, status = "unauthenticated", 401
	case errors.Is(e, f.ErrForbidden):
		code, status = "forbidden", 403
	case errors.Is(e, f.ErrNotFound):
		code, status = "not_found", 404
	case errors.Is(e, f.ErrConflict):
		code, status = "conflict", 409
	}
	out := struct {
		Code   string `json:"code"`
		Reason string `json:"reason,omitempty"`
	}{Code: code, Reason: string(f.ErrorReason(e))}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(out)
}
