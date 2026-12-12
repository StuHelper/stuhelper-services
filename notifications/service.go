package notifications

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/StuHelper/stuhelper-platform/cache"
	"github.com/google/uuid"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var _ Consumer = (*Service)(nil)

type inboxKey struct {
	owner, revision string
	query           ListQuery
}

type Service struct {
	inbox    *cache.ReadThroughCache[inboxKey, []Notification]
	repo     Repository
	resolver Resolver
	config   Config
	now      func() time.Time
}

func New(repo Repository, resolver Resolver, config Config, now func() time.Time) (*Service, error) {
	if repo == nil || resolver == nil || config.ReadRetention <= 0 || config.ReadRetention > DefaultReadRetention ||
		config.UnreadRetention <= 0 || config.UnreadRetention > DefaultUnreadRetention ||
		config.AggregationWindow <= 0 || config.AggregationWindow > config.UnreadRetention || config.CleanupBatch < 1 || config.CleanupBatch > 10000 || config.ResolveTimeout <= 0 {
		return nil, ErrInput
	}
	if now == nil {
		now = time.Now
	}
	return &Service{repo: repo, resolver: resolver, config: config, now: now, inbox: cache.New[inboxKey, []Notification](256, 30*time.Second)}, nil
}

type ownerRevisionReader interface {
	OwnerRevision(context.Context, string, RetentionCutoffs) (string, error)
}

// OwnerRevision returns a lightweight per-owner revision token for conditional HTTP 304 checks.
func (s *Service) OwnerRevision(ctx context.Context, owner string) (string, bool, error) {
	if !valid(owner, 256) || s.repo == nil {
		return "", false, nil
	}
	reader, ok := s.repo.(ownerRevisionReader)
	if !ok {
		return "", false, nil
	}
	window, err := s.durations(ctx)
	if err != nil {
		return "", false, err
	}
	rev, err := reader.OwnerRevision(ctx, owner, window.cutoffs(s.now().UTC()))
	if err != nil {
		return "", false, err
	}
	return rev, true, nil
}

func valid(s string, max int) bool {
	return s != "" && len(s) <= max && strings.TrimSpace(s) == s && utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}
func parseUUID(s string) (string, error) {
	if len(s) != 36 {
		return "", ErrInput
	}
	u, err := uuid.Parse(s)
	if err != nil {
		return "", ErrInput
	}
	return u.String(), nil
}
func ownerOK(owner string) error {
	if owner == "" {
		return ErrUnauthenticated
	}
	if !valid(owner, 256) {
		return ErrInput
	}
	return nil
}
func (s *Service) Consume(ctx context.Context, d Event) (res Result, retErr error) {
	started := time.Now()
	defer func() {
		if s.config.Observer == nil {
			return
		}
		suppressed := map[string]int{}
		delivered := 0
		for _, entry := range res.Recipients {
			if entry.ID != "" {
				delivered++
			}
			if entry.SuppressionReason != "" {
				suppressed[entry.SuppressionReason]++
			}
		}
		s.config.Observer.ObserveConsume(ConsumeObservation{
			Source:     d.Source,
			Type:       d.Type,
			TitleKey:   d.TitleKey,
			Delivered:  delivered,
			Suppressed: suppressed,
			Ignored:    res.Ignored,
			Err:        retErr,
			Duration:   time.Since(started),
		})
	}()
	if d.Revision < 1 || !valid(d.Subject, 512) || !valid(d.EventType, 128) || !valid(d.ID, 256) || !valid(d.Source, 80) {
		return Result{}, ErrInput
	}
	// Bound the submitted list before sorting and deduplicating.
	if len(d.Recipients) < 1 || len(d.Recipients) > 20 {
		return Result{}, ErrInput
	}
	recipients := slices.Clone(d.Recipients)
	for _, recipient := range recipients {
		if !valid(recipient, 256) {
			return Result{}, ErrInput
		}
	}
	slices.Sort(recipients)
	d.Recipients = slices.Compact(recipients)
	if err := validateTitle(d.Type, d.defaultPresentation()); err != nil {
		return Result{}, err
	}
	if len(d.Presentations) > len(d.Recipients) || (len(d.Presentations) != 0 && d.Type != "business") {
		return Result{}, ErrInput
	}
	for recipient, presentation := range d.Presentations {
		if _, ok := slices.BinarySearch(d.Recipients, recipient); !ok {
			return Result{}, ErrInput
		}
		if err := validateTitle(d.Type, presentation); err != nil {
			return Result{}, err
		}
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return Result{}, ErrInput
	}
	hash := sha256.Sum256(raw)
	digest := hex.EncodeToString(hash[:])
	if d.TitleKey == "notifications.interaction.like" && (d.Subject == d.Target.ID || d.Subject == d.Target.Kind+"/"+d.Target.ID) {
		// A pre-upgrade writer may already have committed this identity.
		if reader, ok := s.repo.(interface {
			ReplayDelivery(context.Context, string, string, string) (Result, bool, error)
		}); ok {
			if saved, found, err := reader.ReplayDelivery(ctx, d.Source, d.ID, digest); found || err != nil {
				return saved, err
			}
		}
		return Result{}, ErrInput
	}
	window, err := s.durations(ctx)
	if err != nil {
		return Result{}, err
	}
	return s.repo.Consume(ctx, d, digest, s.now, window.aggregation)
}

// ListSnapshot holds one live resolution of the notifications and their targets.
type ListSnapshot struct {
	items []Notification
	next  *Cursor
}

// Revision includes delivery state and the live presentation of every target.
// Notification identity and original event fields are immutable.
func (p ListSnapshot) Revision() string {
	h := sha256.New()
	fmt.Fprintf(h, "%v\n", p.next)
	for _, item := range p.items {
		fmt.Fprintf(h, "%q %d %s %v %q %q\n", item.ID, item.Count, item.UpdatedAt.Format(time.RFC3339Nano), item.ReadAt, item.TargetStatus, item.TitleParams)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Service) ListFiltered(ctx context.Context, owner string, q ListQuery) (Page, error) {
	snapshot, err := s.PrepareList(ctx, owner, q)
	if err != nil {
		return Page{}, err
	}
	return snapshot.Page()
}

func (p ListSnapshot) Page() (Page, error) {
	out := Page{Items: p.items}
	if p.next != nil {
		b, err := json.Marshal(p.next)
		if err != nil {
			return Page{}, ErrUnavailable
		}
		out.NextCursor = base64.RawURLEncoding.EncodeToString(b)
	}
	return out, nil
}

func (s *Service) PrepareList(ctx context.Context, owner string, q ListQuery) (ListSnapshot, error) {
	if e := ownerOK(owner); e != nil {
		return ListSnapshot{}, e
	}
	if q.Limit < 1 || q.Limit > 100 || len(q.Cursor) > 1024 {
		return ListSnapshot{}, ErrInput
	}
	if q.Box != "" && !validBox(q.Box) {
		return ListSnapshot{}, ErrInput
	}
	if q.Type != "" && !validNotificationType(q.Type) {
		return ListSnapshot{}, ErrInput
	}
	var cursor Cursor
	if q.Cursor != "" {
		b, e := base64.RawURLEncoding.DecodeString(q.Cursor)
		if e != nil {
			return ListSnapshot{}, ErrInput
		}
		dec := json.NewDecoder(strings.NewReader(string(b)))
		dec.DisallowUnknownFields()
		if dec.Decode(&cursor) != nil {
			return ListSnapshot{}, ErrInput
		}
		if cursor.UpdatedAt.IsZero() {
			return ListSnapshot{}, ErrInput
		}
		id, e := parseUUID(cursor.ID)
		if e != nil {
			return ListSnapshot{}, ErrInput
		}
		cursor.ID = id
		if cursor.Box != q.Box || cursor.Type != q.Type || cursor.UnreadOnly != q.UnreadOnly {
			return ListSnapshot{}, ErrInput
		}
	}
	window, e := s.durations(ctx)
	if e != nil {
		return ListSnapshot{}, e
	}
	cutoffs := window.cutoffs(s.now().UTC())
	load := func(call context.Context) ([]Notification, error) {
		return s.repo.ListFiltered(call, owner, q, cursor, q.Limit+1, cutoffs)
	}
	var rows []Notification
	if repo, ok := s.repo.(ownerRevisionReader); ok && q.Cursor == "" {
		rev, err := repo.OwnerRevision(ctx, owner, cutoffs)
		if err != nil {
			return ListSnapshot{}, err
		}
		rows, e = s.inbox.Get(ctx, inboxKey{owner, rev, q}, load)
		rows = slices.Clone(rows)
	} else {
		rows, e = load(ctx)
	}
	if e != nil {
		return ListSnapshot{}, e
	}
	out := ListSnapshot{items: rows}
	if len(rows) > q.Limit {
		out.items = rows[:q.Limit]
		last := out.items[q.Limit-1]
		out.next = &Cursor{UpdatedAt: last.UpdatedAt, ID: last.ID, Box: q.Box, Type: q.Type, UnreadOnly: q.UnreadOnly}
	}
	if err := s.resolvePage(ctx, owner, out.items); err != nil {
		return ListSnapshot{}, err
	}
	return out, nil
}

func (s *Service) UnreadSummary(ctx context.Context, owner string) (UnreadSummary, error) {
	if e := ownerOK(owner); e != nil {
		return UnreadSummary{}, e
	}
	window, err := s.durations(ctx)
	if err != nil {
		return UnreadSummary{}, err
	}
	return s.repo.UnreadSummary(ctx, owner, s.now().UTC().Add(-window.unread))
}
func (s *Service) MarkRead(ctx context.Context, owner, id string) (UnreadSummary, error) {
	if e := ownerOK(owner); e != nil {
		return UnreadSummary{}, e
	}
	normalized, e := parseUUID(id)
	if e != nil {
		return UnreadSummary{}, ErrInput
	}
	window, err := s.durations(ctx)
	if err != nil {
		return UnreadSummary{}, err
	}
	return s.repo.MarkRead(ctx, owner, normalized, s.retentionTime(window))
}
func (s *Service) MarkAllReadFiltered(ctx context.Context, owner string, filter ReadFilter) (UnreadSummary, error) {
	if e := ownerOK(owner); e != nil {
		return UnreadSummary{}, e
	}
	if filter.Box != "" && !validBox(filter.Box) {
		return UnreadSummary{}, ErrInput
	}
	if filter.Type != "" && !validNotificationType(filter.Type) {
		return UnreadSummary{}, ErrInput
	}
	window, err := s.durations(ctx)
	if err != nil {
		return UnreadSummary{}, err
	}
	return s.repo.MarkAllReadFiltered(ctx, owner, filter, s.retentionTime(window))
}
func (s *Service) Delete(ctx context.Context, owner, id string) (UnreadSummary, error) {
	if e := ownerOK(owner); e != nil {
		return UnreadSummary{}, e
	}
	normalized, err := parseUUID(id)
	if err != nil {
		return UnreadSummary{}, err
	}
	window, err := s.durations(ctx)
	if err != nil {
		return UnreadSummary{}, err
	}
	return s.repo.Delete(ctx, owner, normalized, s.retentionTime(window))
}
func (s *Service) Preferences(ctx context.Context, owner string) (Preferences, error) {
	if e := ownerOK(owner); e != nil {
		return Preferences{}, e
	}
	return s.repo.Preferences(ctx, owner)
}

func (s *Service) UpdatePreferences(ctx context.Context, owner string, patch PreferencesUpdate) (Preferences, error) {
	if e := ownerOK(owner); e != nil {
		return Preferences{}, e
	}
	if patch.ReplyEnabled == nil && patch.LikeEnabled == nil {
		return Preferences{}, ErrInput
	}
	return s.repo.UpdatePreferences(ctx, owner, patch)
}

// Cleanup performs one bounded batch. The host schedules further batches.
func (s *Service) Cleanup(ctx context.Context) (int64, error) {
	started := time.Now()
	var deleted int64
	window, err := s.durations(ctx)
	if err == nil {
		deleted, err = s.repo.Cleanup(ctx, window.cutoffs(s.now().UTC()), s.config.CleanupBatch)
	}
	if s.config.Observer != nil {
		s.config.Observer.ObserveCleanup(CleanupObservation{
			Deleted:   deleted,
			FullBatch: err == nil && deleted == int64(s.config.CleanupBatch),
			Err:       err,
			Duration:  time.Since(started),
		})
	}
	return deleted, err
}

// MaintenanceStats reports PII-free retention backlog and deduplication table growth.
func (s *Service) MaintenanceStats(ctx context.Context) (MaintenanceStats, error) {
	window, err := s.durations(ctx)
	if err != nil {
		return MaintenanceStats{}, err
	}
	return s.repo.MaintenanceStats(ctx, window.cutoffs(s.now().UTC()))
}

// CloseAccount permanently deletes personal notifications and preferences for owner
// and installs a durable write fence against delayed event delivery or access.
func (s *Service) CloseAccount(ctx context.Context, owner, closureID string) error {
	if !valid(owner, 256) || !valid(closureID, 256) {
		return ErrInput
	}
	closer, ok := s.repo.(AccountCloser)
	if !ok {
		return ErrUnavailable
	}
	return closer.CloseAccount(ctx, owner, closureID, s.now().UTC())
}
