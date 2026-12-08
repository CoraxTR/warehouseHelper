package usecase

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"warehouseHelper/internal/domain"
)

// Подделки швов модуля: репозиторий в памяти и нотифаер, который записывает
// отправки (и умеет отказывать по нужному чату).

type fakeRepo struct {
	seq     int64
	rows    map[int64]*domain.Notification
	marks   map[string]time.Time // "id/chat" → маркер доставки
	created int
	updated int
	deleted int
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{rows: map[int64]*domain.Notification{}, marks: map[string]time.Time{}}
}

func (r *fakeRepo) CreateNotification(_ context.Context, n domain.Notification, sentAt time.Time) (int64, error) {
	r.seq++
	n.ID = r.seq
	n.CreatedAt = sentAt
	for i := range n.Targets {
		n.Targets[i].LastSentAt = sentAt
	}
	r.rows[n.ID] = &n
	r.created++
	return n.ID, nil
}

func (r *fakeRepo) UpdateNotification(_ context.Context, n domain.Notification, sentAt time.Time) error {
	old, ok := r.rows[n.ID]
	if !ok {
		return domain.ErrNotificationNotFound
	}
	for i := range n.Targets {
		if n.Targets[i].LastSentAt.IsZero() {
			n.Targets[i].LastSentAt = sentAt
		}
	}
	n.CreatedAt = old.CreatedAt
	r.rows[n.ID] = &n
	r.updated++
	return nil
}

func (r *fakeRepo) DeleteNotification(_ context.Context, id int64) error {
	delete(r.rows, id)
	r.deleted++
	return nil
}

func (r *fakeRepo) GetNotification(_ context.Context, id int64) (*domain.Notification, error) {
	n, ok := r.rows[id]
	if !ok {
		//nolint:nilnil // контракт порта: «строки нет» — (nil, nil)
		return nil, nil
	}
	copy := *n
	copy.Targets = append([]domain.NotifTargetState(nil), n.Targets...)
	return &copy, nil
}

func (r *fakeRepo) ListNotifications(_ context.Context, scope domain.NotifScope, ownerChatID int64) ([]domain.Notification, error) {
	all := r.sorted()
	out := make([]domain.Notification, 0, len(all))
	for _, n := range all {
		if n.Scope != scope {
			continue
		}
		if scope == domain.NotifScopePersonal && n.OwnerChatID != ownerChatID {
			continue
		}
		out = append(out, *n)
	}
	return out, nil
}

func (r *fakeRepo) ListAllNotifications(context.Context) ([]domain.Notification, error) {
	out := make([]domain.Notification, 0)
	for _, n := range r.sorted() {
		out = append(out, *n)
	}
	return out, nil
}

func (r *fakeRepo) MarkTargetSent(_ context.Context, id int64, key domain.NotifTarget, at time.Time) error {
	n, ok := r.rows[id]
	if !ok {
		return domain.ErrNotificationNotFound
	}
	for i := range n.Targets {
		if n.Targets[i].Key == key {
			n.Targets[i].LastSentAt = at
			r.marks[fmt.Sprintf("%d/%s", id, key)] = at
		}
	}
	return nil
}

func (r *fakeRepo) sorted() []*domain.Notification {
	ids := make([]int64, 0, len(r.rows))
	for id := range r.rows {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	out := make([]*domain.Notification, 0, len(ids))
	for _, id := range ids {
		out = append(out, r.rows[id])
	}
	return out
}

// fakeNotifier — запись отправок; failFor — чат, который «отвалился».
type fakeNotifier struct {
	connected map[domain.NotifTarget]bool
	failFor   map[domain.NotifTarget]bool
	sent      []sentNotif
}

type sentNotif struct {
	key         domain.NotifTarget
	ownerChatID int64
	text        string
}

func newFakeNotifier() *fakeNotifier {
	return &fakeNotifier{
		connected: map[domain.NotifTarget]bool{
			domain.NotifTargetWarehouse: true,
			domain.NotifTargetCommon:    true,
			domain.NotifTargetDM:        true,
		},
		failFor: map[domain.NotifTarget]bool{},
	}
}

func (n *fakeNotifier) Connected(key domain.NotifTarget) bool { return n.connected[key] }

func (n *fakeNotifier) Send(_ context.Context, key domain.NotifTarget, ownerChatID int64, text string) error {
	if n.failFor[key] {
		return fmt.Errorf("telegram: чат %s недоступен", key)
	}
	n.sent = append(n.sent, sentNotif{key: key, ownerChatID: ownerChatID, text: text})
	return nil
}

// helper: юзкейс с подменёнными часами.
func newTestUC(t *testing.T, now func() time.Time) (*UseCase, *fakeRepo, *fakeNotifier) {
	t.Helper()
	repo := newFakeRepo()
	notifier := newFakeNotifier()
	uc := New(repo, notifier)
	uc.SetClock(now)
	return uc, repo, notifier
}

// helper: момент в зоне склада.
func at(y int, m time.Month, d, hh, mm int) time.Time {
	return time.Date(y, m, d, hh, mm, 0, 0, mskZone)
}

// mskZone — зона склада в тестах: расписание считается по локальным часам
// процесса, в тестах это фиксированная МСК.
var mskZone = time.FixedZone("MSK", 3*60*60)
