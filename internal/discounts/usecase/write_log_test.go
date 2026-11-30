package usecase

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"warehouseHelper/internal/discounts"
)

// Журнал правок скидок: на каждую запись в лог уходит строка с шагом расчёта,
// парой, «было → стало» и владельцем значения. В БД журнала нет (решение
// владельца 14.09.2026: эпизоды и created_at не заводим), поэтому лог —
// единственный след правки: по нему отвечаем на «кто и когда это поменял».
func TestDiscountWriteLogged(t *testing.T) {
	buf := captureLogs(t)

	pct := int16(20)
	pair := PairState{
		Key:        discounts.LotKey{ProductID: "p1", BestBefore: day(11)},
		ProductID:  "p1",
		BestBefore: day(11),
	}
	uc := NewUseCase(nil, nil, nil, nil, nil, nil, ktDayClock())
	uc.applyWrites("срок", []PairState{pair}, []discounts.DiscountWrite{{
		ProductID:    "p1",
		BestBefore:   day(11),
		General:      &pct,
		Source:       discounts.ReasonExpiry,
		GeneralOwner: discounts.OwnerExpiry.String(),
	}})

	line := buf()
	for _, want := range []string{"правка скидки", "step=срок", "product_id=p1", "was=нет", "now=20", "owner=expiry"} {
		if !strings.Contains(line, want) {
			t.Fatalf("в журнале нет %q:\n%s", want, line)
		}
	}
}

// Снятие значения тоже попадает в журнал: «было 20 → стало нет».
func TestDiscountRemovalLogged(t *testing.T) {
	buf := captureLogs(t)

	was := int16(20)
	pair := PairState{
		Key:          discounts.LotKey{ProductID: "p1", BestBefore: day(11)},
		ProductID:    "p1",
		BestBefore:   day(11),
		AppliedPlain: &was,
	}
	uc := NewUseCase(nil, nil, nil, nil, nil, nil, ktDayClock())
	uc.applyWrites("окно: выход", []PairState{pair}, []discounts.DiscountWrite{{
		ProductID:  "p1",
		BestBefore: day(11),
	}})

	line := buf()
	for _, want := range []string{`step="окно: выход"`, "was=20", "now=нет"} {
		if !strings.Contains(line, want) {
			t.Fatalf("в журнале нет %q:\n%s", want, line)
		}
	}
}

// Пустой батч в журнал не пишет: работы не было.
func TestDiscountNoWritesNoLog(t *testing.T) {
	buf := captureLogs(t)

	uc := NewUseCase(nil, nil, nil, nil, nil, nil, ktDayClock())
	uc.applyWrites("срок", nil, nil)

	if line := buf(); strings.Contains(line, "правка скидки") {
		t.Fatalf("журнал на пустом батче:\n%s", line)
	}
}

// captureLogs — перехват slog на время теста: возвращает функцию с содержимым.
func captureLogs(t *testing.T) func() string {
	t.Helper()

	buf := &bytes.Buffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	return buf.String
}
