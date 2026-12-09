package usecase

import (
	"context"
	"testing"

	"warehouseHelper/internal/discounts"
)

// Оборот теста: месяц (30 дней) — 30 шт, то есть 1 шт в день.
const monthTurnover = 30

// surplusAfter — имитация приёмки на паре стока: остаток 10 шт, оборот 1 шт/день.
// Приход 100 шт тем же сроком — избытка быть не может не должно: 110 шт за
// D дней при скорости 1 шт/день не продать.
func TestSurplusAfter_IncomingCreatesSurplus(t *testing.T) {
	now := recalcNow(0)
	// Срок через 10 дней: продадим 10 шт, остальное — избыток.
	lot := day(10)
	h := newRecalcHarness(now, lotInput("p1", "Сыр", lot, 10))
	h.turnover("p1", monthTurnover)

	got, err := h.uc.SurplusAfter(context.Background(), now, []discounts.IncomingLot{
		{ProductID: "p1", Name: "Сыр", BestBefore: lot, Qty: 100},
	})
	if err != nil {
		t.Fatalf("SurplusAfter: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("строк избытка: %d, ждали 1 (%+v)", len(got), got)
	}

	f := got[0]
	if f.CumQty != 110 || f.PlannedQty != 10 || f.Excess != 100 {
		t.Fatalf("CumQty/PlannedQty/Excess = %d/%d/%d, ждали 110/10/100", f.CumQty, f.PlannedQty, f.Excess)
	}
	if f.Coeff <= 1 {
		t.Fatalf("коэффициент %v, ждали > 1", f.Coeff)
	}
}

// Приход без остатка: товара в стоке нет вовсе — считаем как 0 + приход. Это и
// есть «приёмка на нулевой остаток».
func TestSurplusAfter_EmptyStockUsesIncomingOnly(t *testing.T) {
	now := recalcNow(0)
	lot := day(10)
	h := newRecalcHarness(now)
	h.turnover("p1", monthTurnover)

	got, err := h.uc.SurplusAfter(context.Background(), now, []discounts.IncomingLot{
		{ProductID: "p1", Name: "Сыр", BestBefore: lot, Qty: 50},
	})
	if err != nil {
		t.Fatalf("SurplusAfter: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("строк избытка: %d, ждали 1 (%+v)", len(got), got)
	}
	if got[0].CumQty != 50 || got[0].Excess != 40 {
		t.Fatalf("CumQty/Excess = %d/%d, ждали 50/40", got[0].CumQty, got[0].Excess)
	}
}

// Оборота нет (первый раз принимаем товар) — сравнивать не с чем, избытка нет:
// в отчёте не должно быть ни одной строки.
func TestSurplusAfter_NoTurnoverNoSurplus(t *testing.T) {
	now := recalcNow(0)
	h := newRecalcHarness(now)

	got, err := h.uc.SurplusAfter(context.Background(), now, []discounts.IncomingLot{
		{ProductID: "p1", Name: "Сыр", BestBefore: day(10), Qty: 500},
	})
	if err != nil {
		t.Fatalf("SurplusAfter: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("строк избытка: %d, ждали 0 (%+v)", len(got), got)
	}
}

// Приход укладывается в оборот — избытка нет, строку не показываем. Здесь ровно
// «сколько продадим»: 5 шт на стоке + 5 шт прихода = 10 шт к сроку при обороте
// 1 шт/день за 10 дней. Коэффициент ровно 1 — это ещё не избыток (строгое >).
func TestSurplusAfter_IncomingFitsTurnover(t *testing.T) {
	now := recalcNow(0)
	lot := day(10)
	h := newRecalcHarness(now, lotInput("p1", "Сыр", lot, 5))
	h.turnover("p1", monthTurnover)

	got, err := h.uc.SurplusAfter(context.Background(), now, []discounts.IncomingLot{
		{ProductID: "p1", Name: "Сыр", BestBefore: lot, Qty: 5},
	})
	if err != nil {
		t.Fatalf("SurplusAfter: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("строк избытка: %d, ждали 0 (%+v)", len(got), got)
	}
}

// Приход раскладывается по срокам: избыток считается по каждой паре отдельно,
// накопленный остаток идёт FIFO — приход дальнего срока поднимает CumQty и у
// себя, и у более далёких сроков.
func TestSurplusAfter_SurplusPerLot(t *testing.T) {
	now := recalcNow(0)
	near, far := day(10), day(40)
	h := newRecalcHarness(now, lotInput("p1", "Сыр", near, 5))
	h.turnover("p1", monthTurnover)

	got, err := h.uc.SurplusAfter(context.Background(), now, []discounts.IncomingLot{
		{ProductID: "p1", Name: "Сыр", BestBefore: near, Qty: 30},
		{ProductID: "p1", Name: "Сыр", BestBefore: far, Qty: 100},
	})
	if err != nil {
		t.Fatalf("SurplusAfter: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("строк избытка: %d, ждали 2 (%+v)", len(got), got)
	}
	// Ближний срок: 35 шт к 10-му дню, продадим 10 — избыток 25.
	if got[0].BestBefore != near || got[0].Excess != 25 {
		t.Fatalf("ближняя строка: %v, ждали срок %v с избытком 25", got[0], near)
	}
	// Дальний: накоплено 135, продадим 40 — избыток 95.
	if got[1].BestBefore != far || got[1].Excess != 95 {
		t.Fatalf("дальняя строка: %v, ждали срок %v с избытком 95", got[1], far)
	}
}
