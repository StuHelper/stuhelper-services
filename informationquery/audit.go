package informationquery

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/StuHelper/stuhelper-platform/admin"
)

type auditPurposeKey struct{}

type auditPurpose struct {
	category string
	ticket   string
}

const batchPreviewPurpose = "batch_preview"

var operatorPurposes = []string{"support", "moderation", "investigation", "compliance"}
var ticketPattern = regexp.MustCompile("^[A-Z][A-Z0-9]{1,15}-[1-9][0-9]{0,18}$")

func validPurpose(category, ticket string) bool {
	return slices.Contains(operatorPurposes, category) && (ticket == "" || ticketPattern.MatchString(ticket))
}

func withAuditPurpose(ctx context.Context, a Audit) context.Context {
	return context.WithValue(ctx, auditPurposeKey{}, auditPurpose{category: a.Purpose, ticket: a.TicketReference})
}

// SanitizeAuditForContext uses the validated request purpose in provider audits
// and applies batch disclosure limits. Providers must preserve the request context.
func SanitizeAuditForContext(ctx context.Context, a Audit) Audit {
	if purpose, ok := ctx.Value(auditPurposeKey{}).(auditPurpose); ok {
		a.Purpose = purpose.category
		a.TicketReference = purpose.ticket
		if purpose.category == batchPreviewPurpose {
			a = sanitizePreviewAudit(a)
		}
	}
	return SanitizeAudit(a)
}

func sanitizePreviewAudit(a Audit) Audit {
	a.Purpose = batchPreviewPurpose
	a.TicketReference = ""
	a.Targets = nil
	a.TargetScopes = nil
	return a
}

func sanitizeString(v string, max int) string {
	v = strings.ToValidUTF8(v, "\uFFFD")
	var b strings.Builder
	b.Grow(min(len(v), max*4))
	count := 0
	for _, r := range v {
		if unicode.IsControl(r) {
			continue
		}
		if count >= max {
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

// SanitizeAudit normalizes an Audit entry so malformed inputs or nil slices never
// corrupt append-only storage or violate the OpenAPI AuditPage response schema.
func SanitizeAudit(a Audit) Audit {
	a.Actor = sanitizeString(a.Actor, 2048)
	a.RequestID = sanitizeString(a.RequestID, 128)
	if !a.Scope.Valid() {
		a.Scope = admin.Global
	}
	if !slices.Contains(auditChannels, a.Channel) {
		a.Channel = "unknown"
	}
	if a.Channel != "bot_group" {
		a.TargetGroup = ""
	} else {
		a.TargetGroup = sanitizeString(a.TargetGroup, 128)
	}
	if !slices.Contains(auditActions, a.Action) {
		a.Action = "unknown"
	}
	if _, ok := parseSettingsRevision(a.Revision); a.Action != "settings.update" || !ok {
		a.Revision = ""
	}
	switch {
	case a.Action == "batch.preview", a.Action == "provider.query" && a.Purpose == batchPreviewPurpose:
		a = sanitizePreviewAudit(a)
	case !validPurpose(a.Purpose, a.TicketReference):
		a.Purpose, a.TicketReference = "", ""
	}
	if a.Action != "batch.preview" || !slices.Contains(kinds, a.LeadKind) {
		a.LeadKind = ""
		a.LeadDigest = ""
	}
	if len(a.LeadDigest) != 64 || strings.ContainsFunc(a.LeadDigest, func(r rune) bool {
		return !strings.ContainsRune("0123456789abcdef", r)
	}) {
		a.LeadDigest = ""
	}
	if !slices.Contains(auditResults, a.Result) {
		a.Result = "unknown"
	}
	if a.Result == "success" || !slices.Contains(auditReasons, a.Reason) {
		a.Reason = ""
	}
	if a.Count < 0 {
		a.Count = 0
	}
	targets := make([]string, 0, len(a.Targets))
	for _, t := range a.Targets {
		if ct := sanitizeString(t, 2048); ct != "" {
			targets = append(targets, ct)
		}
	}
	a.Targets = targets
	fields := make([]string, 0, len(a.Fields))
	for _, f := range a.Fields {
		if slices.Contains(categories, f) && !slices.Contains(fields, f) {
			fields = append(fields, f)
		}
	}
	a.Fields = fields
	basis := make([]string, 0, len(a.Basis))
	for _, item := range a.Basis {
		if cb := sanitizeString(item, 128); cb != "" && !slices.Contains(basis, cb) {
			basis = append(basis, cb)
		}
	}
	a.Basis = basis
	return a
}
