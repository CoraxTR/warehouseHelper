package usecase

import (
	"context"
	"errors"
	"testing"
	"time"

	"warehouseHelper/internal/domain"
)

// Тесты сценариев уведомлений: валидация и нормализация записи, проход
// планировщика (отправка одного раза за слот, догон после простоя, отказ
// одного чата не мешает другому) и границы видимости личных уведомлений.

func TestSaveValidation(t *testing.T) {
	uc, _, _ := newTestUC(t, func() time.Time { return at(2026, time.December, 8, 10, 0) })

	cases := []struct {
		name string
		n    domain.Notification
		want error
	}{
		{"пустой текст", domain.Notification{
			Scope: domain.NotifScopeShared, Kind: domain.NotifKindDaily, AtTime: "09:00",
			Text: "   ", Targets: []domain.NotifTargetState{{Key: domain.NotifTargetWarehouse}},
		}, ErrNoText},
		{"время не разобрано", domain.Notification{
			Scope: domain.NotifScopeShared, Kind: domain.NotifKindDaily, AtTime: "25:00",
			Text: "Смена", Targets: []domain.NotifTargetState{{Key: domain.NotifTargetWarehouse}},
		}, ErrBadTime},
		{"дни недели пусты", domain.Notification{
			Scope: domain.NotifScopeShared, Kind: domain.NotifKindWeekly, AtTime: "09:00", Text: "Смена",
		}, ErrNoDays},
		{"неизвестная периодичность", domain.Notification{
			Scope: domain.NotifScopeShared, Kind: "hourly", AtTime: "09:00", Text: "Смена",
		}, ErrBadKind},
		{"ни одного чата", domain.Notification{
			Scope: domain.NotifScopeShared, Kind: domain.NotifKindDaily, AtTime: "09:00", Text: "Смена",
		}, ErrNoChats},
		{"личное без владельца", domain.Notification{
			Scope: domain.NotifScopePersonal, Kind: domain.NotifKindDaily, AtTime: "09:00", Text: "Смена",
		}, ErrNoOwner},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := uc.Save(t.Context(), c.n)
			if !errors.Is(err, c.want) {
				t.Fatalf("ошибка: %v, ожидали %v", err, c.want)
			}
		})
	}
}

func TestSaveNormalizesAndStoresTargets(t *testing.T) {
	uc, repo, _ := newTestUC(t, func() time.Time { return at(2026, time.December, 8, 10, 0) })

	err := uc.Save(t.Context(), domain.Notification{
		Scope:  domain.NotifScopeShared,
		Kind:   domain.NotifKindMonthly,
		AtTime: "9:5",
		Text:   "  Проверить сроки  ",
		Days:   []int{20, 5, 5, 40},
		Targets: []domain.NotifTargetState{
			{Key: domain.NotifTargetCommon},
			{Key: domain.NotifTargetWarehouse},
		},
	})
	if err != nil {
		t.Fatalf("сохранение: %v", err)
	}

	stored := repo.rows[1]
	if stored.AtTime != "09:05" {
		t.Fatalf("время: %q, ожидали 09:05", stored.AtTime)
	}
	if stored.Text != "Проверить сроки" {
		t.Fatalf("текст: %q", stored.Text)
	}
	if len(stored.Days) != 2 || stored.Days[0] != 5 || stored.Days[1] != 20 {
		t.Fatalf("дни: %v, ожидали [5 20]", stored.Days)
	}
	if len(stored.Targets) != 2 {
		t.Fatalf("получатели: %v", stored.Targets)
	}
}

func TestSaveDropsUnconnectedChat(t *testing.T) {
	uc, repo, notifier := newTestUC(t, func() time.Time { return at(2026, time.December, 8, 10, 0) })
	notifier.connected[domain.NotifTargetCommon] = false

	if err := uc.Save(t.Context(), domain.Notification{
		Scope: domain.NotifScopeShared, Kind: domain.NotifKindDaily, AtTime: "09:00", Text: "Смена",
		Targets: []domain.NotifTargetState{{Key: domain.NotifTargetWarehouse}, {Key: domain.NotifTargetCommon}},
	}); err != nil {
		t.Fatalf("сохранение: %v", err)
	}

	stored := repo.rows[1]
	if len(stored.Targets) != 1 || stored.Targets[0].Key != domain.NotifTargetWarehouse {
		t.Fatalf("получатели: %v, ожидали только склад", stored.Targets)
	}
}

func TestSaveUpdateKeepsDeliveryMark(t *testing.T) {
	// Правка текста в 15:00 у уведомления на 09:00 не должна переотправлять
	// сегодняшнее: маркер слота 09:00 сохраняется.
	now := at(2026, time.December, 8, 15, 0)
	uc, repo, _ := newTestUC(t, func() time.Time { return now })

	if err := uc.Save(t.Context(), domain.Notification{
		Scope: domain.NotifScopeShared, Kind: domain.NotifKindDaily, AtTime: "09:00", Text: "Смена",
		Targets: []domain.NotifTargetState{{Key: domain.NotifTargetWarehouse}},
	}); err != nil {
		t.Fatalf("создание: %v", err)
	}
	// Слот уже прошёл: имитируем доставку, как это сделал бы Tick.
	if err := repo.MarkTargetSent(t.Context(), 1, domain.NotifTargetWarehouse, at(2026, time.December, 8, 9, 0)); err != nil {
		t.Fatalf("маркер: %v", err)
	}

	if err := uc.Save(t.Context(), domain.Notification{
		ID: 1, Scope: domain.NotifScopeShared, Kind: domain.NotifKindDaily, AtTime: "09:00", Text: "Новый текст",
		Targets: []domain.NotifTargetState{{Key: domain.NotifTargetWarehouse}},
	}); err != nil {
		t.Fatalf("правка: %v", err)
	}

	got := repo.rows[1]
	if got.Text != "Новый текст" {
		t.Fatalf("текст не обновился: %q", got.Text)
	}
	if want := at(2026, time.December, 8, 9, 0); !got.Targets[0].LastSentAt.Equal(want) {
		t.Fatalf("маркер доставки: %v, ожидали %v", got.Targets[0].LastSentAt, want)
	}
}

func TestSaveRejectsForeignScope(t *testing.T) {
	uc, repo, _ := newTestUC(t, func() time.Time { return at(2026, time.December, 8, 10, 0) })

	if err := uc.Save(t.Context(), domain.Notification{
		Scope: domain.NotifScopePersonal, OwnerChatID: 111, Kind: domain.NotifKindDaily,
		AtTime: "09:00", Text: "Моё",
	}); err != nil {
		t.Fatalf("создание личного: %v", err)
	}

	// Через страницу (общая область) чужое личное не правится.
	err := uc.Save(t.Context(), domain.Notification{
		ID: 1, Scope: domain.NotifScopeShared, Kind: domain.NotifKindDaily, AtTime: "09:00", Text: "Подмена",
		Targets: []domain.NotifTargetState{{Key: domain.NotifTargetWarehouse}},
	})
	if !errors.Is(err, domain.ErrNotificationNotFound) {
		t.Fatalf("ошибка: %v, ожидали «не найдено»", err)
	}
	if repo.rows[1].Text != "Моё" {
		t.Fatalf("запись изменилась: %q", repo.rows[1].Text)
	}
}

func TestTickSendsOncePerSlot(t *testing.T) {
	now := at(2026, time.December, 8, 9, 5)
	uc, repo, notifier := newTestUC(t, func() time.Time { return now })

	if err := uc.Save(t.Context(), domain.Notification{
		Scope: domain.NotifScopeShared, Kind: domain.NotifKindDaily, AtTime: "09:00", Text: "Открыть смену",
		Targets: []domain.NotifTargetState{{Key: domain.NotifTargetWarehouse}, {Key: domain.NotifTargetCommon}},
	}); err != nil {
		t.Fatalf("создание: %v", err)
	}
	// Создание закрыло прошедший слот, поэтому для проверки рассылки сдвигаем
	// маркеры назад — как если бы уведомление жило с прошлой недели.
	repo.rows[1].Targets[0].LastSentAt = at(2026, time.December, 7, 9, 0)
	repo.rows[1].Targets[1].LastSentAt = at(2026, time.December, 7, 9, 0)

	uc.Tick(t.Context())
	if len(notifier.sent) != 2 {
		t.Fatalf("отправок: %d, ожидали 2", len(notifier.sent))
	}
	slot := at(2026, time.December, 8, 9, 0)
	for _, tr := range repo.rows[1].Targets {
		if !tr.LastSentAt.Equal(slot) {
			t.Fatalf("маркер %s: %v, ожидали момент слота %v", tr.Key, tr.LastSentAt, slot)
		}
	}

	// Второй тик в тот же день — тишина.
	uc.Tick(t.Context())
	if len(notifier.sent) != 2 {
		t.Fatalf("повторная отправка: всего %d", len(notifier.sent))
	}
}

func TestTickCatchesUpAfterDowntime(t *testing.T) {
	// Процесс не работал в 09:00; поднялся в 12:00 — уведомление уходит.
	now := at(2026, time.December, 8, 12, 0)
	uc, repo, notifier := newTestUC(t, func() time.Time { return now })

	if err := uc.Save(t.Context(), domain.Notification{
		Scope: domain.NotifScopeShared, Kind: domain.NotifKindDaily, AtTime: "09:00", Text: "Открыть смену",
		Targets: []domain.NotifTargetState{{Key: domain.NotifTargetWarehouse}},
	}); err != nil {
		t.Fatalf("создание: %v", err)
	}
	repo.rows[1].Targets[0].LastSentAt = at(2026, time.December, 7, 9, 0)

	uc.Tick(t.Context())
	if len(notifier.sent) != 1 {
		t.Fatalf("догон не сработал: отправок %d", len(notifier.sent))
	}
}

func TestTickBeforeSlotIsSilent(t *testing.T) {
	uc, _, notifier := newTestUC(t, func() time.Time { return at(2026, time.December, 8, 8, 59) })

	if err := uc.Save(t.Context(), domain.Notification{
		Scope: domain.NotifScopeShared, Kind: domain.NotifKindDaily, AtTime: "09:00", Text: "Смена",
		Targets: []domain.NotifTargetState{{Key: domain.NotifTargetWarehouse}},
	}); err != nil {
		t.Fatalf("создание: %v", err)
	}

	uc.Tick(t.Context())
	if len(notifier.sent) != 0 {
		t.Fatalf("до слота отправили %d сообщений", len(notifier.sent))
	}
}

// TestOnceRequiresFutureDate — разовое без даты и с прошедшей датой не
// сохраняется; сегодняшняя дата допустима.
func TestOnceRequiresFutureDate(t *testing.T) {
	uc, repo, _ := newTestUC(t, func() time.Time { return at(2026, time.December, 8, 10, 0) })
	ctx := context.Background()
	now := uc.now()
	past := domain.DateOnly(now).AddDate(0, 0, -1)
	today := domain.DateOnly(now)

	base := domain.Notification{
		Scope: domain.NotifScopeShared, Text: "разовое", Kind: domain.NotifKindOnce,
		AtTime: "09:00", Targets: []domain.NotifTargetState{{Key: domain.NotifTargetCommon}},
	}
	if err := uc.Save(ctx, base); !errors.Is(err, ErrNoDate) {
		t.Fatalf("без даты: %v", err)
	}
	withPast := base
	withPast.RunDate = &past
	if err := uc.Save(ctx, withPast); !errors.Is(err, ErrDateInPast) {
		t.Fatalf("прошедшая дата: %v", err)
	}
	withToday := base
	withToday.RunDate = &today
	if err := uc.Save(ctx, withToday); err != nil {
		t.Fatalf("сегодняшняя дата: %v", err)
	}
	if len(repo.rows) != 1 {
		t.Fatalf("сохранено %d уведомлений, ожидали 1", len(repo.rows))
	}
}

func TestTickRetriesFailedChatOnly(t *testing.T) {
	now := at(2026, time.December, 8, 9, 5)
	uc, repo, notifier := newTestUC(t, func() time.Time { return now })
	notifier.failFor[domain.NotifTargetCommon] = true

	if err := uc.Save(t.Context(), domain.Notification{
		Scope: domain.NotifScopeShared, Kind: domain.NotifKindDaily, AtTime: "09:00", Text: "Смена",
		Targets: []domain.NotifTargetState{{Key: domain.NotifTargetWarehouse}, {Key: domain.NotifTargetCommon}},
	}); err != nil {
		t.Fatalf("создание: %v", err)
	}
	yesterday := at(2026, time.December, 7, 9, 0)
	for i := range repo.rows[1].Targets {
		repo.rows[1].Targets[i].LastSentAt = yesterday
	}

	uc.Tick(t.Context())
	if len(notifier.sent) != 1 || notifier.sent[0].key != domain.NotifTargetWarehouse {
		t.Fatalf("первый проход: %v", notifier.sent)
	}
	for _, tr := range repo.rows[1].Targets {
		if tr.Key == domain.NotifTargetCommon && !tr.LastSentAt.Equal(yesterday) {
			t.Fatalf("маркер отказавшего чата сдвинулся: %v", tr.LastSentAt)
		}
	}

	// Чат ожил: догоняет только он, склад не получает второй раз.
	notifier.failFor[domain.NotifTargetCommon] = false
	uc.Tick(t.Context())
	if len(notifier.sent) != 2 || notifier.sent[1].key != domain.NotifTargetCommon {
		t.Fatalf("второй проход: %v", notifier.sent)
	}
}

func TestTickMonthlyShiftsToLastDay(t *testing.T) {
	// «31 числа» в феврале 2027 (28 дней) уходит 28-го.
	uc, repo, notifier := newTestUC(t, func() time.Time { return at(2027, time.February, 28, 10, 1) })

	if err := uc.Save(t.Context(), domain.Notification{
		Scope: domain.NotifScopeShared, Kind: domain.NotifKindMonthly, AtTime: "10:00", Text: "Инвентаризация",
		Days:    []int{31},
		Targets: []domain.NotifTargetState{{Key: domain.NotifTargetWarehouse}},
	}); err != nil {
		t.Fatalf("создание: %v", err)
	}
	repo.rows[1].Targets[0].LastSentAt = at(2027, time.January, 31, 10, 0)

	uc.Tick(t.Context())
	if len(notifier.sent) != 1 {
		t.Fatalf("28 февраля: отправок %d, ожидали 1", len(notifier.sent))
	}
}

func TestTickWeeklyOtherDayIsSilent(t *testing.T) {
	// 9 декабря 2026 — среда; уведомление только на вторник.
	uc, repo, notifier := newTestUC(t, func() time.Time { return at(2026, time.December, 9, 9, 30) })

	if err := uc.Save(t.Context(), domain.Notification{
		Scope: domain.NotifScopePersonal, OwnerChatID: 777, Kind: domain.NotifKindWeekly,
		AtTime: "09:00", Text: "Позвонить поставщику", Days: []int{2},
	}); err != nil {
		t.Fatalf("создание: %v", err)
	}
	repo.rows[1].Targets[0].LastSentAt = at(2026, time.December, 1, 9, 0)

	uc.Tick(t.Context())
	if len(notifier.sent) != 0 {
		t.Fatalf("среда: отправили %d", len(notifier.sent))
	}
}

func TestPersonalSendsToOwnerChat(t *testing.T) {
	uc, repo, notifier := newTestUC(t, func() time.Time { return at(2026, time.December, 8, 9, 1) })

	if err := uc.Save(t.Context(), domain.Notification{
		Scope: domain.NotifScopePersonal, OwnerChatID: 777, OwnerName: "Борис",
		Kind: domain.NotifKindDaily, AtTime: "09:00", Text: "Позвонить поставщику",
	}); err != nil {
		t.Fatalf("создание: %v", err)
	}
	repo.rows[1].Targets[0].LastSentAt = at(2026, time.December, 7, 9, 0)

	uc.Tick(t.Context())
	if len(notifier.sent) != 1 {
		t.Fatalf("отправок: %d", len(notifier.sent))
	}
	if notifier.sent[0].key != domain.NotifTargetDM || notifier.sent[0].ownerChatID != 777 {
		t.Fatalf("получатель: %+v", notifier.sent[0])
	}
	if got := repo.rows[1].Targets[0].Key; got != domain.NotifTargetDM {
		t.Fatalf("получатель в записи: %q", got)
	}
}

func TestMineReturnsOnlyOwn(t *testing.T) {
	uc, _, _ := newTestUC(t, func() time.Time { return at(2026, time.December, 8, 10, 0) })

	for _, owner := range []int64{111, 222} {
		if err := uc.Save(t.Context(), domain.Notification{
			Scope: domain.NotifScopePersonal, OwnerChatID: owner, Kind: domain.NotifKindDaily,
			AtTime: "09:00", Text: "Личное",
		}); err != nil {
			t.Fatalf("создание: %v", err)
		}
	}

	list, err := uc.Mine(t.Context(), 111)
	if err != nil {
		t.Fatalf("список: %v", err)
	}
	if len(list) != 1 || list[0].OwnerChatID != 111 {
		t.Fatalf("список владельца 111: %v", list)
	}
}

func TestDeleteOwnRejectsForeign(t *testing.T) {
	uc, repo, _ := newTestUC(t, func() time.Time { return at(2026, time.December, 8, 10, 0) })

	if err := uc.Save(t.Context(), domain.Notification{
		Scope: domain.NotifScopePersonal, OwnerChatID: 111, Kind: domain.NotifKindDaily,
		AtTime: "09:00", Text: "Личное",
	}); err != nil {
		t.Fatalf("создание: %v", err)
	}

	if err := uc.DeleteOwn(t.Context(), 1, 222); !errors.Is(err, domain.ErrNotificationNotFound) {
		t.Fatalf("чужое удаление: %v, ожидали «не найдено»", err)
	}
	if _, ok := repo.rows[1]; !ok {
		t.Fatal("чужое уведомление удалилось")
	}
	if err := uc.DeleteOwn(t.Context(), 1, 111); err != nil {
		t.Fatalf("своё удаление: %v", err)
	}
	if _, ok := repo.rows[1]; ok {
		t.Fatal("своё уведомление не удалилось")
	}
}
