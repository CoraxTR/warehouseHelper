package usecase

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"warehouseHelper/internal/discounts"
)

// Повышение не даёт права стоять в активных сверх окна ёмкости: постоянная пара,
// которой ступень подняла скидку, но которая не влезла в окно, печатается в
// «доступно для допродажи», а в активных остаются ровно 12 слотовых
// (решение владельца 02.12.2026).
func TestPlanPreviewKeepsRaisedPermanentOutOfWindow(t *testing.T) {
	inputs := make([]discounts.Input, 0, 13)
	for i := 1; i <= 12; i++ {
		inputs = append(inputs, lotInput(
			"p"+strconv.Itoa(i), "Товар "+strconv.Itoa(i), day(10), 1, shelfLifeInput(40),
		))
	}
	// Тринадцатый товар: постоянная 5 % и ступень по сроку 10 % выше неё —
	// именно так Портерхаус 14.12 и Ти-Бон 14.12 попадали в активные сверх окна.
	inputs = append(inputs, lotInput(
		"perm", "Портерхаус", day(13), 3,
		shelfLifeInput(40), permanentInput(5, day(200)),
	))

	h := newSlotHarness(recalcNow(1), inputs...)
	h.uc.SetWindowCap(12)

	prev, err := h.uc.PlanPreview(context.Background(), 10)
	if err != nil {
		t.Fatalf("PlanPreview: %v", err)
	}

	before, after := splitPlan(prev.Text)
	if got := countPlanLines(before); got != 12 {
		t.Fatalf("активных строк %d, want 12 (ёмкость окна):\n%s", got, prev.Text)
	}
	if !strings.Contains(after, "Портерхаус") {
		t.Errorf("постоянная пара с повышением не ушла в допродажу:\n%s", prev.Text)
	}
}

// splitPlan — текст до «Доступно для допродажи» и после неё.
func splitPlan(text string) (before, after string) {
	const head = "Доступно для допродажи"
	if i := strings.Index(text, head); i >= 0 {
		return text[:i], text[i:]
	}

	return text, ""
}

// countPlanLines — сколько позиций перечислено строками «1. », «2. » и т. д.
func countPlanLines(text string) int {
	n := 0
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if isPlanLine(line) {
			n++
		}
	}

	return n
}

// isPlanLine — строка перечисления плана: «12. …».
func isPlanLine(line string) bool {
	dot := strings.Index(line, ".")
	if dot <= 0 || dot > 2 {
		return false
	}
	for _, r := range line[:dot] {
		if r < '0' || r > '9' {
			return false
		}
	}

	return true
}
