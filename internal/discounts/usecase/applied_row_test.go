package usecase

import (
	"testing"

	"warehouseHelper/internal/discounts"
)

// tbPair — Ти-Бон как в проде 26.11: постоянная 5 % в карточке, ручная сайта
// 30 %, ручная ТГ 40 %. telegramPlain — значение ТГ-колонки (его пишет план
// 14:00): до рассылки nil. posted — лот уже в опубликованном посте рассылки.
func tbPair(telegramPlain *int16, posted bool) PairState {
	bb := testDay.AddDate(0, 0, 11)
	manual := int16(30)
	tg := int16(40)
	perm := int16(5)

	return PairState{
		Key:            discounts.LotKey{ProductID: "tb", BestBefore: bb},
		ProductID:      "tb",
		Name:           "Ти-Бон",
		BestBefore:     bb,
		Qty:            16,
		DaysLeft:       11,
		Manual:         &manual,
		TelegramManual: &tg,
		Permanent:      &perm,
		Applied:        &manual,
		TelegramPlain:  telegramPlain,
		TelegramPosted: posted,
	}
}

// До рассылки актуальные показывают сайт: 30 % ручная, а не 40 % из ТГ.
func TestAppliedRowBeforeMailingShowsSite(t *testing.T) {
	row := tbPair(nil, false).AppliedRow()
	if row.Percent != 30 || row.Source != discounts.SourceManual {
		t.Fatalf("до рассылки %d %s, want 30 manual", row.Percent, row.Source)
	}
}

// План 14:00 записал ТГ-колонку, но пост ещё не опубликован: в актуальных
// обязана стоять скидка сайта. Показывать план будущим — та самая жалоба
// владельца 01.12.2026 («в дайджесте после 14:00 скидка, которая ещё только
// будет»).
func TestAppliedRowAfterPlanBeforePostShowsSite(t *testing.T) {
	plain := int16(40)
	row := tbPair(&plain, false).AppliedRow()
	if row.Percent != 30 || row.Source != discounts.SourceManual {
		t.Fatalf("после плана до поста %d %s, want 30 manual", row.Percent, row.Source)
	}
}

// После публикации поста — значение подписчиков с меткой ТГ, а не «постоянная».
func TestAppliedRowAfterMailingShowsTelegram(t *testing.T) {
	plain := int16(40)
	row := tbPair(&plain, true).AppliedRow()
	if row.Percent != 40 || row.Source != discounts.SourceTelegramManual {
		t.Fatalf("после рассылки %d %s, want 40 manual_tg", row.Percent, row.Source)
	}
}

// Ручная ТГ занимает слот: с постоянной в карточке строка не «постоянная» —
// иначе товар печатался дважды (07.12 и 28.12).
func TestManualTelegramTakesSlotOverPermanent(t *testing.T) {
	if tbPair(nil, false).Row().Permanent {
		t.Fatal("ручная ТГ с постоянной в карточке помечена «постоянной»: слот не занят")
	}
}
