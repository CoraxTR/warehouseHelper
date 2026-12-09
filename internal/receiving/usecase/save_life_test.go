package usecase

import (
	"context"
	"testing"
	"time"

	"warehouseHelper/internal/receiving"
)

// Процент остатка срока: остаток дней к общему сроку годности товара
// (products.shelf_life). Сегодня — 09.12.2026, срок товара 30 дней.
func TestPercentLeft(t *testing.T) {
	today := time.Date(2026, time.December, 9, 15, 40, 0, 0, time.UTC)

	cases := []struct {
		name       string
		bestBefore string
		shelfLife  int16
		want       int
	}{
		{"свежая партия — весь срок", "2027-01-08", 30, 100},   // 30 дней из 30
		{"три четверти и больше", "2026-12-31", 30, 73},        // 22 дня — 73 %
		{"ровно половина", "2026-12-24", 30, 50},               // 15 дней — 50 %
		{"меньше половины", "2026-12-14", 30, 17},              // 5 дней — 17 %
		{"последний день срока", "2026-12-09", 30, 0},          // 0 дней
		{"партия просрочена", "2026-12-01", 30, 0},             // остаток отрицательный → 0 %
		{"срок товара не задан", "2026-12-20", 0, -1},          // считать не от чего
		{"дата партии не разобралась", "", 30, -1},             // процента нет
		{"мусор в дате", "20.12.2026", 30, -1},                 // формат не ISO
		{"срок 365: осталось 200 дней", "2027-06-27", 365, 55}, // 200 из 365
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := percentLeft(c.bestBefore, c.shelfLife, today); got != c.want {
				t.Fatalf("percentLeft(%q, %d) = %d, ждали %d", c.bestBefore, c.shelfLife, got, c.want)
			}
		})
	}
}

// Пороги подсветки (решение владельца 09.12.2026): <50 % — красный, <75 % —
// янтарный, границы строгие.
func TestPercentLevel(t *testing.T) {
	cases := []struct {
		percent int
		want    string
	}{
		{-1, ""},    // процент не считается — строку не красим
		{0, "crit"}, // просрочено
		{49, "crit"},
		{50, "warn"}, // ровно половина — ещё не красный
		{74, "warn"},
		{75, ""}, // ровно три четверти — уже не подсвечиваем
		{100, ""},
	}

	for _, c := range cases {
		if got := percentLevel(c.percent); got != c.want {
			t.Fatalf("percentLevel(%d) = %q, ждали %q", c.percent, got, c.want)
		}
	}
}

// Строка отчёта — пара «товар + срок»: у двух товаров с одинаковым именем
// строки разные, иначе избыток посчитался бы не тому товару.
func TestBuildReport_SplitsProductsWithSameName(t *testing.T) {
	bb := time.Date(2026, time.December, 20, 0, 0, 0, 0, time.UTC)
	units := []receiving.Unit{
		{ProductID: "p1", ProductName: "Сыр", BestBefore: bb, Weighted: true, WeightG: 500},
		{ProductID: "p2", ProductName: "Сыр", BestBefore: bb, Weighted: true, WeightG: 700},
		{ProductID: "p1", ProductName: "Сыр", BestBefore: bb, Weighted: true, WeightG: 300},
	}

	rows := buildReport(units)
	if len(rows) != 2 {
		t.Fatalf("строк: %d, ждали 2 (%+v)", len(rows), rows)
	}
	if rows[0].ProductID != "p1" || rows[0].Qty != 2 || rows[0].QtyKg != 0.8 {
		t.Fatalf("строка p1: %+v, ждали 2 шт и 0.8 кг", rows[0])
	}
	if rows[1].ProductID != "p2" || rows[1].Qty != 1 {
		t.Fatalf("строка p2: %+v, ждали 1 шт", rows[1])
	}
	// Процент по умолчанию не посчитан: его ставит buildReportWithLife.
	if rows[0].Percent != -1 {
		t.Fatalf("Percent = %d, ждали -1 (срок товара ещё не прочитан)", rows[0].Percent)
	}
}

// stubForecaster — шов имитации избытка: запоминает приход, отдаёт заданные
// строки избытка.
type stubForecaster struct {
	incoming []receiving.IncomingLot
	lots     []receiving.ExcessLot
	err      error
}

func (s *stubForecaster) SurplusAfter(_ context.Context, _ time.Time, incoming []receiving.IncomingLot) ([]receiving.ExcessLot, error) {
	s.incoming = incoming

	return s.lots, s.err
}

// Отчёт черновика несёт имитацию избытка: считает её шов, а не страница —
// именно эти строки печатаются под наименованием на «Приёмка сохранена».
// Заодно фиксируем, что в приход уходит строка отчёта (одна единица = штука).
func TestPreview_CarriesExcess(t *testing.T) {
	uc, _ := newTestReceive()
	forecast := &stubForecaster{lots: []receiving.ExcessLot{
		{ProductID: "p1", BestBefore: d(time.December, 20), CumQty: 12, PlannedQty: 4, Excess: 8},
	}}
	uc.SetSurplusForecaster(forecast)

	res, err := uc.Preview(context.Background(), "sup-1", []receiving.ScanEntry{{Raw: itemBarcode}})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if len(res.Excess) != 1 || res.Excess[0].Excess != 8 {
		t.Fatalf("избыток в отчёте: %+v", res.Excess)
	}
	if len(forecast.incoming) != 1 || forecast.incoming[0].ProductID != "p1" || forecast.incoming[0].Qty != 1 {
		t.Fatalf("приход имитации: %+v", forecast.incoming)
	}
}
