package usecase

import (
	"context"
	"testing"
	"time"

	"warehouseHelper/internal/discounts"
)

// Запрет движка (ручная 0 в колонке сайта на ближнем сроке) гасит лестницу по
// сроку и избыток, а постоянную скидку поставщика не снимает: она пол канала и
// на паре с нулём, и на накрытых сроках (решение владельца 22.12.2026).

// permanentBanInput — пара входа с постоянной скидкой поставщика: процент и дата
// окончания (действует до неё включительно).
func permanentBanInput(bb time.Time, manual, plain *int16, percent int16, until time.Time) discounts.Input {
	return discounts.Input{
		ProductID:      "p1",
		Name:           "Товар",
		BestBefore:     bb,
		Qty:            1,
		GeneralManual:  manual,
		GeneralPlain:   plain,
		Permanent:      &percent,
		PermanentUntil: &until,
	}
}

// Под запретом без ручной побеждает только постоянная; движковые кандидаты
// мертвы, а без постоянной скидки нет вовсе.
func TestDesiredPermanentUnderBan(t *testing.T) {
	f := banFixtures()
	until := f.today.AddDate(0, 0, 30)
	plain40, plain10 := int16(40), int16(10)

	pairs := Evaluate([]discounts.Input{
		permanentBanInput(f.bb(10), new(int16(0)), nil, 5, until),
		permanentBanInput(f.bb(20), nil, &plain40, 5, until),
		f.input(f.bb(30), nil, &plain10),
	}, nil, f.today)

	want := []struct {
		name string
		pct  *int16
		src  discounts.Source
	}{
		{"пара с ручным нулём", new(int16(5)), discounts.SourcePermanent},
		{"накрытая каскадом", new(int16(5)), discounts.SourcePermanent},
		{"накрытая без постоянной", nil, discounts.SourceNone},
	}
	for i, w := range want {
		pct, src := pairs[i].Desired()
		if src != w.src {
			t.Errorf("%s: источник %v, want %v", w.name, src, w.src)
		}
		switch {
		case w.pct == nil && pct != nil:
			t.Errorf("%s: процент %d, want nil", w.name, *pct)
		case w.pct != nil && (pct == nil || *pct != *w.pct):
			t.Errorf("%s: процент %v, want %d", w.name, pct, *w.pct)
		default:
			// Процент совпал (в том числе оба nil) — проверено.
		}
	}
}

// banWrites не снимает пару, у которой остаётся постоянная: значение и снятие
// истёкшей доводит permanentWrites, иначе на пару вышло бы две правки.
func TestBanWritesKeepPermanent(t *testing.T) {
	f := banFixtures()
	until := f.today.AddDate(0, 0, 30)
	plain10 := int16(10)

	pairs := Evaluate([]discounts.Input{
		permanentBanInput(f.bb(20), new(int16(0)), &plain10, 5, until),
		permanentBanInput(f.bb(30), nil, &plain10, 5, until),
	}, nil, f.today)

	if w := banWrites(pairs); len(w) != 0 {
		t.Fatalf("banWrites тронул пары с постоянной: %+v", w)
	}
}

// permanentWrites под запретом ставит пол канала поверх движкового значения
// (оно снимается запретом), не дублирует уже стоящую постоянную и снимает своё
// истёкшее значение.
func TestPermanentWritesUnderBan(t *testing.T) {
	f := banFixtures()
	until := f.today.AddDate(0, 0, 30)
	plain10 := int16(10)

	t.Run("ставит постоянную вместо движкового значения", func(t *testing.T) {
		pairs := Evaluate([]discounts.Input{
			permanentBanInput(f.bb(20), new(int16(0)), &plain10, 5, until),
			permanentBanInput(f.bb(30), nil, &plain10, 5, until),
		}, nil, f.today)

		w := permanentWrites(pairs, nil)
		if len(w) != 2 {
			t.Fatalf("правок %d, want 2 (обе пары под запретом): %+v", len(w), w)
		}
		for _, wr := range w {
			if wr.General == nil || *wr.General != 5 {
				t.Errorf("правка %s: general %v, want 5", wr.BestBefore.Format(time.DateOnly), wr.General)
			}
			if wr.GeneralOwner != discounts.OwnerPermanent.String() {
				t.Errorf("правка %s: владелец %q, want permanent", wr.BestBefore.Format(time.DateOnly), wr.GeneralOwner)
			}
		}
	})

	t.Run("постоянная уже стоит — не пишет", func(t *testing.T) {
		in := permanentBanInput(f.bb(20), new(int16(0)), new(int16(5)), 5, until)
		in.GeneralOwner = discounts.OwnerPermanent.String()
		in.DiscountSource = discounts.SourcePermanent.String()
		pairs := Evaluate([]discounts.Input{in}, nil, f.today)

		if w := permanentWrites(pairs, nil); len(w) != 0 {
			t.Fatalf("перезапись стоящей постоянной: %+v", w)
		}
	})

	t.Run("постоянная истекла под запретом — снимает своё", func(t *testing.T) {
		in := permanentBanInput(f.bb(20), new(int16(0)), new(int16(5)), 0, until)
		in.GeneralOwner = discounts.OwnerPermanent.String()
		pairs := Evaluate([]discounts.Input{in}, nil, f.today)

		w := permanentWrites(pairs, nil)
		if len(w) != 1 || w[0].General != nil {
			t.Fatalf("снятие истёкшей постоянной не записано: %+v", w)
		}
	})
}

// effectiveDiscount: ручной ноль не перекрывает значение с владельцем permanent
// (запрет движка), но у чужого владельца он по-прежнему «0 %».
func TestEffectiveDiscountPermanentFloor(t *testing.T) {
	if got := effectiveDiscount(new(int16(0)), new(int16(5)), discounts.OwnerPermanent); got == nil || *got != 5 {
		t.Errorf("ручной 0 + постоянная: %v, want 5", got)
	}
	if got := effectiveDiscount(new(int16(0)), new(int16(5)), discounts.OwnerExpiry); got == nil || *got != 0 {
		t.Errorf("ручной 0 + движковое значение: %v, want 0", got)
	}
}

// Часовой пересчёт под запретом пишет постоянную паре с ручным нулём.
func TestRecalcSurplusWritesPermanentUnderBan(t *testing.T) {
	now := recalcNow(1)
	h := newRecalcHarness(now, lotInput("p1", "Вырезка Прайм", day(10), 25,
		manualInput(0), permanentInput(7, now.AddDate(0, 0, 30))))

	if err := h.uc.RecalcSurplus(context.Background(), now); err != nil {
		t.Fatalf("RecalcSurplus: %v", err)
	}

	batches := h.batches()
	if len(batches) != 1 || len(batches[0]) != 1 {
		t.Fatalf("батчи правок: %+v", batches)
	}
	w := batches[0][0]
	if w.General == nil || *w.General != 7 {
		t.Fatalf("general правки %v, want 7", w.General)
	}
	if w.GeneralOwner != discounts.OwnerPermanent.String() {
		t.Errorf("владелец %q, want permanent", w.GeneralOwner)
	}
}

// Отчёт по факту под запретом показывает постоянную (и на паре с нулём, и на
// накрытых сроках), а пара без постоянной в него не попадает.
func TestStandingDigestPermanentUnderBan(t *testing.T) {
	now := recalcNow(1)
	h := newRecalcHarness(now,
		lotInput("p1", "Товар", day(10), 5, manualInput(0), permanentInput(9, now.AddDate(0, 0, 30))),
		lotInput("p1", "Товар", day(20), 5),
	)

	if err := h.uc.RecalcSurplus(context.Background(), now); err != nil {
		t.Fatalf("RecalcSurplus: %v", err)
	}

	d := h.uc.Digest(12)
	if len(d.Discounts) != 1 {
		t.Fatalf("актуальных строк %d, want 1 (постоянная под запретом): %+v", len(d.Discounts), d.Discounts)
	}
	r := d.Discounts[0]
	if r.Percent != 9 || r.Source != discounts.SourcePermanent || !r.Permanent {
		t.Errorf("строка отчёта %+v, want 9 %% постоянная", r)
	}
}

// В отчёт избытков пара под запретом не отдаёт движковых кандидатов: её скидка
// сайта — только постоянная.
func TestSurplusLotsBanKeepsOnlyPermanent(t *testing.T) {
	now := recalcNow(1)
	h := newRecalcHarness(now,
		lotInput("p1", "Товар", day(10), 100, manualInput(0), permanentInput(12, now.AddDate(0, 0, 30))),
		lotInput("p1", "Товар", day(20), 100, permanentInput(12, now.AddDate(0, 0, 30))),
	)
	h.turnover("p1", 1)

	lots, err := h.uc.SurplusLots(context.Background(), now)
	if err != nil {
		t.Fatalf("SurplusLots: %v", err)
	}
	if len(lots) == 0 {
		t.Fatal("избытков нет — фикстура не дала избытка")
	}
	for _, l := range lots {
		if l.Site == nil || *l.Site != 12 {
			t.Errorf("пара %s: скидка сайта %v, want 12 (постоянная)", l.BestBefore.Format(time.DateOnly), l.Site)
		}
	}
}
