// Package usecase — сценарии модуля «Уведомления»: список и правка общих
// уведомлений для страницы раздела «Внутренние задачи», личные уведомления
// сотрудника и минутный проход планировщика, который рассылает наступившие
// слоты. Правило расписания (включая «31-е → последний день месяца») живёт в
// domain и здесь только применяется.
package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"warehouseHelper/internal/domain"
	"warehouseHelper/internal/metrics"
)

// trackPkg — имя модуля в метриках длительности вызовов.
const trackPkg = "notifications"

// MaxTextLen — предельная длина текста уведомления (символов). В телеграме
// лимит 4096, но напоминание в чат склада длиннее тысячи — уже не напоминание.
const MaxTextLen = 1000

// tickInterval — период прохода планировщика: раз в минуту, как у остальных
// расписаний проекта. Секунды не важны, догон после простоя — есть.
const tickInterval = time.Minute

// Ошибки валидации: форма страницы и бот-диалог переводят их в свои тексты.
var (
	ErrNoText      = errors.New("не указан текст уведомления")
	ErrTextTooLong = fmt.Errorf("текст уведомления длиннее %d символов", MaxTextLen)
	ErrBadTime     = errors.New("время не в формате ЧЧ:ММ")
	ErrNoDays      = errors.New("не выбраны дни")
	ErrBadKind     = errors.New("неизвестная периодичность")
	ErrBadScope    = errors.New("неизвестная область уведомления")
	ErrNoChats     = errors.New("не выбран ни один чат")
	ErrNoOwner     = errors.New("личное уведомление без владельца")
	ErrNoDate      = errors.New("не указана дата разового уведомления")
	ErrDateInPast  = errors.New("дата разового уведомления уже прошла")
)

// UseCase — сценарии модуля.
type UseCase struct {
	repo   Repository
	notify Notifier

	// Диалог личных уведомлений в личке бота (bot.go): шов бота и черновики по
	// chat_id. Черновик живёт в памяти: рестарт теряет незаконченный диалог,
	// сохранённые уведомления остаются в БД.
	mu     sync.Mutex
	bot    BotSender
	drafts map[int64]*draft

	// now — часы юзкейса (в тестах подменяются). Время локальное: расписание
	// задаётся по часам склада, как у остальных модулей проекта.
	now func() time.Time
}

// New собирает юзкейс. notify может быть nil (тесты без отправки): проход
// тогда считает доставку успешной и только пишет маркеры.
func New(repo Repository, notify Notifier) *UseCase {
	return &UseCase{
		repo:   repo,
		notify: notify,
		now:    time.Now,
		drafts: make(map[int64]*draft),
	}
}

// SetClock подменяет часы юзкейса (тесты).
func (uc *UseCase) SetClock(now func() time.Time) { uc.now = now }

// ---- Чтение ----

// Shared — общие уведомления для страницы раздела «Внутренние задачи».
func (uc *UseCase) Shared(ctx context.Context) ([]domain.Notification, error) {
	done := metrics.Track(trackPkg, "Shared")
	defer done()

	return uc.repo.ListNotifications(ctx, domain.NotifScopeShared, 0)
}

// Mine — личные уведомления владельца (бот: «Мои уведомления»).
func (uc *UseCase) Mine(ctx context.Context, chatID int64) ([]domain.Notification, error) {
	done := metrics.Track(trackPkg, "Mine")
	defer done()

	if chatID == 0 {
		return nil, nil
	}
	return uc.repo.ListNotifications(ctx, domain.NotifScopePersonal, chatID)
}

// Get — уведомление по id; удалено — domain.ErrNotificationNotFound.
func (uc *UseCase) Get(ctx context.Context, id int64) (*domain.Notification, error) {
	n, err := uc.repo.GetNotification(ctx, id)
	if err != nil {
		return nil, err
	}
	if n == nil {
		return nil, domain.ErrNotificationNotFound
	}
	return n, nil
}

// ConnectedTargets — получатели, реально подключённые в конфиге: их предлагает
// форма страницы (выбирать чат, в который бот не пишет, незачем).
func (uc *UseCase) ConnectedTargets() []domain.NotifTarget {
	out := make([]domain.NotifTarget, 0, 2)
	for _, key := range []domain.NotifTarget{domain.NotifTargetWarehouse, domain.NotifTargetCommon} {
		if uc.notify != nil && uc.notify.Connected(key) {
			out = append(out, key)
		}
	}
	return out
}

// ---- Запись ----

// Save создаёт (ID == 0) или обновляет уведомление. Общие уведомления
// правятся со страницы, личные — из бота; область и владелец у существующей
// записи не меняются (личное нельзя «опубликовать» в чат и наоборот).
func (uc *UseCase) Save(ctx context.Context, n domain.Notification) error {
	done := metrics.Track(trackPkg, "Save")
	defer done()

	if err := uc.validate(&n); err != nil {
		return err
	}

	now := uc.now()
	if n.ID == 0 {
		if _, err := uc.repo.CreateNotification(ctx, n, now); err != nil {
			return fmt.Errorf("создание уведомления: %w", err)
		}
		return nil
	}

	existing, err := uc.Get(ctx, n.ID)
	if err != nil {
		return err
	}
	if existing.Scope != n.Scope || existing.OwnerChatID != n.OwnerChatID {
		// Чужая запись: личное уведомление другого сотрудника или попытка
		// сменить область через форму.
		return domain.ErrNotificationNotFound
	}

	// Маркеры доставки известных получателей сохраняются: правка текста не
	// должна переотправлять сегодняшнее. Новый получатель получает now.
	marks := make(map[domain.NotifTarget]time.Time, len(existing.Targets))
	for _, t := range existing.Targets {
		marks[t.Key] = t.LastSentAt
	}
	for i := range n.Targets {
		n.Targets[i].LastSentAt = marks[n.Targets[i].Key]
	}

	if err := uc.repo.UpdateNotification(ctx, n, now); err != nil {
		return fmt.Errorf("правка уведомления: %w", err)
	}
	return nil
}

// Delete удаляет уведомление (общее — со страницы, личное — владельцем из бота).
func (uc *UseCase) Delete(ctx context.Context, id int64) error {
	done := metrics.Track(trackPkg, "Delete")
	defer done()

	if err := uc.repo.DeleteNotification(ctx, id); err != nil {
		return fmt.Errorf("удаление уведомления: %w", err)
	}
	return nil
}

// DeleteOwn удаляет личное уведомление владельца: чужое и общее — не найдено.
func (uc *UseCase) DeleteOwn(ctx context.Context, id, ownerChatID int64) error {
	n, err := uc.Get(ctx, id)
	if err != nil {
		return err
	}
	if n.Scope != domain.NotifScopePersonal || n.OwnerChatID != ownerChatID {
		return domain.ErrNotificationNotFound
	}
	return uc.Delete(ctx, id)
}

// ---- Планировщик ----

// Run — минутный проход до отмены ctx. Первый тик сразу: проспанное время
// (сон ПК, рестарт) догоняется в тот же день. Блокируется до отмены ctx:
// вызывать только из горутины (app.background).
func (uc *UseCase) Run(ctx context.Context) {
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	for {
		uc.Tick(ctx)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick — один проход планировщика: для каждого уведомления, у которого слот
// сегодняшнего дня уже наступил, отправить текст в чаты, где за этот слот
// доставки ещё не было. Ошибки только логируются — повтор на следующем тике.
// Вынесен из Run, чтобы тесты гоняли проход без тикера.
func (uc *UseCase) Tick(ctx context.Context) {
	done := metrics.Track(trackPkg, "Tick")
	defer done()

	list, err := uc.repo.ListAllNotifications(ctx)
	if err != nil {
		slog.Info(fmt.Sprintf("уведомления: список для рассылки: %v", err))
		return
	}

	now := uc.now()
	for _, n := range list {
		slot, ok := n.SlotFor(now)
		if !ok || now.Before(slot) {
			continue
		}
		for _, t := range n.Targets {
			if !t.LastSentAt.Before(slot) {
				continue // за этот слот уже отправлено
			}
			if err := uc.send(ctx, n, t.Key); err != nil {
				slog.Info(fmt.Sprintf("уведомления: %d в чат %s: %v (повтор на следующем тике)", n.ID, t.Key, err))
				continue
			}
			// Маркер — момент СЛОТА, а не тика: так повторная отправка
			// распознаётся независимо от того, вовремя проснулся процесс.
			if err := uc.repo.MarkTargetSent(ctx, n.ID, t.Key, slot); err != nil {
				slog.Info(fmt.Sprintf("уведомления: маркер доставки %d/%s: %v", n.ID, t.Key, err))
			}
		}
	}
}

// send — отправка с nil-нотифаером (тесты): считаем доставленным, чтобы
// проверять расписание, а не телеграм.
func (uc *UseCase) send(ctx context.Context, n domain.Notification, key domain.NotifTarget) error {
	if uc.notify == nil {
		return nil
	}
	return uc.notify.Send(ctx, key, n.OwnerChatID, n.Text)
}

// ---- Валидация ----

// validate нормализует и проверяет уведомление перед записью: текст, время,
// периодичность, дни и получателей. Меняет n (AtTime, Days, Targets).
func (uc *UseCase) validate(n *domain.Notification) error {
	n.Text = strings.TrimSpace(n.Text)
	switch {
	case n.Text == "":
		return ErrNoText
	case len([]rune(n.Text)) > MaxTextLen:
		return ErrTextTooLong
	}

	clock, ok := domain.NormalizeClock(n.AtTime)
	if !ok {
		return ErrBadTime
	}
	n.AtTime = clock

	days, err := normalizeDays(*n)
	if err != nil {
		return err
	}
	n.Days = days

	// Разовое: дата обязательна и не в прошлом (сегодня можно — время решит,
	// уйдёт ли оно сегодня). У остальных видов дата не хранится.
	switch {
	case n.Kind != domain.NotifKindOnce:
		n.RunDate = nil
	case n.RunDate == nil:
		return ErrNoDate
	case domain.DateOnly(*n.RunDate).Before(domain.DateOnly(uc.now())):
		return ErrDateInPast
	default:
		// Дата на сегодня или позже: уйдёт, когда наступит её время.
	}

	switch n.Scope {
	case domain.NotifScopeShared:
		n.OwnerChatID = 0
		n.OwnerName = ""
		targets := make([]domain.NotifTargetState, 0, len(n.Targets))
		for _, t := range n.Targets {
			key := t.Key
			if key != domain.NotifTargetWarehouse && key != domain.NotifTargetCommon {
				return ErrNoChats
			}
			if uc.notify != nil && !uc.notify.Connected(key) {
				continue // чат отключили в конфиге — молча выкидываем
			}
			targets = append(targets, domain.NotifTargetState{Key: key})
		}
		if len(targets) == 0 {
			return ErrNoChats
		}
		slices.SortFunc(targets, func(a, b domain.NotifTargetState) int { return strings.Compare(string(a.Key), string(b.Key)) })
		n.Targets = targets
		return nil
	case domain.NotifScopePersonal:
		if n.OwnerChatID == 0 {
			return ErrNoOwner
		}
		n.Targets = []domain.NotifTargetState{{Key: domain.NotifTargetDM}}
		return nil
	default:
		return ErrBadScope
	}
}

// normalizeDays — дни по периодичности: daily их не имеет, weekly — 1..7
// (Пн..Вс), monthly — 1..31. Дубли и мусор отбрасываются, список сортируется.
func normalizeDays(n domain.Notification) ([]int, error) {
	switch n.Kind {
	case domain.NotifKindDaily, domain.NotifKindOnce:
		return nil, nil
	case domain.NotifKindWeekly:
		days := cleanDays(n.Days, 7)
		if len(days) == 0 {
			return nil, ErrNoDays
		}
		return days, nil
	case domain.NotifKindMonthly:
		days := cleanDays(n.Days, 31)
		if len(days) == 0 {
			return nil, ErrNoDays
		}
		return days, nil
	default:
		return nil, ErrBadKind
	}
}

// cleanDays — уникальные дни в диапазоне 1..max, по возрастанию.
func cleanDays(days []int, maxDay int) []int {
	seen := make(map[int]bool, len(days))
	out := make([]int, 0, len(days))
	for _, d := range days {
		if d < 1 || d > maxDay || seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	slices.Sort(out)

	return out
}
