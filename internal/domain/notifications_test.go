package domain

import (
	"testing"
	"time"
)

// Тесты правила расписания: слот дня, сдвиг «31-е → последний день месяца»,
// человеческое описание и разбор времени. Часов у домена нет — все моменты
// задаются явно.

// msk — фиксированная зона склада в тестах (не зависит от TZ машины).
var msk = time.FixedZone("MSK", 3*60*60)

func TestSlotForDaily(t *testing.T) {
	n := Notification{Kind: NotifKindDaily, AtTime: "09:00"}
	now := time.Date(2026, time.December, 8, 13, 21, 0, 0, msk)

	slot, ok := n.SlotFor(now)
	if !ok {
		t.Fatal("ежедневное уведомление: слот не найден")
	}
	want := time.Date(2026, time.December, 8, 9, 0, 0, 0, msk)
	if !slot.Equal(want) {
		t.Fatalf("слот: %v, ожидали %v", slot, want)
	}
	// Слот существует и до наступления времени: тик сам решает, слать ли.
	if _, ok := n.SlotFor(time.Date(2026, time.December, 8, 7, 0, 0, 0, msk)); !ok {
		t.Fatal("слот 09:00 не найден в 07:00")
	}
}

func TestSlotForWeekly(t *testing.T) {
	// 8 декабря 2026 — вторник (ISO 2).
	n := Notification{Kind: NotifKindWeekly, AtTime: "08:30", Days: []int{2, 4}}

	slot, ok := n.SlotFor(time.Date(2026, time.December, 8, 10, 0, 0, 0, msk))
	if !ok {
		t.Fatal("вторник: слот не найден")
	}
	if want := time.Date(2026, time.December, 8, 8, 30, 0, 0, msk); !slot.Equal(want) {
		t.Fatalf("слот: %v, ожидали %v", slot, want)
	}

	// Среда (ISO 3) в списке нет.
	if _, ok := n.SlotFor(time.Date(2026, time.December, 9, 10, 0, 0, 0, msk)); ok {
		t.Fatal("среда: слота быть не должно")
	}

	// Воскресенье — ISO 7, а не 0.
	sunday := Notification{Kind: NotifKindWeekly, AtTime: "12:00", Days: []int{7}}
	if _, ok := sunday.SlotFor(time.Date(2026, time.December, 13, 12, 0, 0, 0, msk)); !ok {
		t.Fatal("воскресенье (день 7): слот не найден")
	}
}

func TestSlotForMonthlyShortMonth(t *testing.T) {
	// Февраль 2027 — 28 дней.
	n := Notification{Kind: NotifKindMonthly, AtTime: "10:00", Days: []int{31}}
	feb28 := time.Date(2027, time.February, 28, 12, 0, 0, 0, msk)

	slot, ok := n.SlotFor(feb28)
	if !ok {
		t.Fatal("28 февраля для «31 числа»: слот не найден")
	}
	if want := time.Date(2027, time.February, 28, 10, 0, 0, 0, msk); !slot.Equal(want) {
		t.Fatalf("слот: %v, ожидали %v", slot, want)
	}

	// 27 февраля — не последний день, слать нечего.
	if _, ok := n.SlotFor(time.Date(2027, time.February, 27, 12, 0, 0, 0, msk)); ok {
		t.Fatal("27 февраля для «31 числа»: слота быть не должно")
	}

	// Март — 31 день, всё как выбрано.
	if _, ok := n.SlotFor(time.Date(2027, time.March, 31, 12, 0, 0, 0, msk)); !ok {
		t.Fatal("31 марта: слот не найден")
	}
}

func TestSlotForMonthlyDedupesShiftedDays(t *testing.T) {
	// Выбраны 30 и 31: в феврале оба дают 28-е. Слот должен быть найден, но
	// отправка одна — получатели у уведомления не зависят от дня.
	n := Notification{Kind: NotifKindMonthly, AtTime: "10:00", Days: []int{30, 31}}
	if _, ok := n.SlotFor(time.Date(2027, time.February, 28, 12, 0, 0, 0, msk)); !ok {
		t.Fatal("28 февраля для «30 и 31»: слот не найден")
	}
	if got := EffectiveMonthDays([]int{30, 31}, time.Date(2027, time.February, 1, 0, 0, 0, 0, msk)); len(got) != 1 || got[0] != 28 {
		t.Fatalf("эффективные дни февраля: %v, ожидали [28]", got)
	}
	// В апреле (30 дней) 31-е подрезается до 30-го и сливается с 30-м.
	if got := EffectiveMonthDays([]int{30, 31}, time.Date(2027, time.April, 1, 0, 0, 0, 0, msk)); len(got) != 1 || got[0] != 30 {
		t.Fatalf("эффективные дни апреля: %v, ожидали [30]", got)
	}
}

func TestEffectiveMonthDays(t *testing.T) {
	march := time.Date(2027, time.March, 15, 0, 0, 0, 0, msk)
	got := EffectiveMonthDays([]int{20, 5, 5, 0, 32}, march)
	want := []int{5, 20, 31}
	if len(got) != len(want) {
		t.Fatalf("дни: %v, ожидали %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("дни: %v, ожидали %v", got, want)
		}
	}
}

func TestNotificationDescription(t *testing.T) {
	cases := []struct {
		name string
		n    Notification
		want string
	}{
		{"ежедневное", Notification{Kind: NotifKindDaily, AtTime: "09:00"}, "каждый день в 09:00"},
		{"дни недели", Notification{Kind: NotifKindWeekly, AtTime: "08:30", Days: []int{4, 1}}, "Пн, Чт в 08:30"},
		{"числа месяца", Notification{Kind: NotifKindMonthly, AtTime: "10:00", Days: []int{20, 5}}, "5 и 20 числа в 10:00"},
		{"одно число", Notification{Kind: NotifKindMonthly, AtTime: "10:00", Days: []int{1}}, "1 числа в 10:00"},
		{"три числа", Notification{Kind: NotifKindMonthly, AtTime: "18:00", Days: []int{1, 10, 20}}, "1, 10 и 20 числа в 18:00"},
		{"31-е с оговоркой", Notification{Kind: NotifKindMonthly, AtTime: "10:00", Days: []int{31}},
			"31 числа в 10:00 (в коротких месяцах — последний день)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.n.Description(); got != c.want {
				t.Fatalf("описание: %q, ожидали %q", got, c.want)
			}
		})
	}
}

// TestSlotForOnce — разовое уведомление срабатывает только в свою дату и
// ничего не досылает на следующий день.
func TestSlotForOnce(t *testing.T) {
	msk := time.FixedZone("MSK", 3*60*60)
	runDate := time.Date(2026, time.December, 15, 0, 0, 0, 0, msk)
	n := Notification{Kind: NotifKindOnce, AtTime: "09:00", RunDate: &runDate}

	slot, ok := n.SlotFor(time.Date(2026, time.December, 15, 9, 5, 0, 0, msk))
	if !ok || !slot.Equal(time.Date(2026, time.December, 15, 9, 0, 0, 0, msk)) {
		t.Fatalf("день разового: %v (%v)", slot, ok)
	}

	if _, ok := n.SlotFor(time.Date(2026, time.December, 16, 9, 5, 0, 0, msk)); ok {
		t.Fatal("на следующий день разовое отправляться не должно")
	}
	if _, ok := (Notification{Kind: NotifKindOnce, AtTime: "09:00"}).SlotFor(runDate); ok {
		t.Fatal("без даты разовое не отправляется")
	}
	if got := n.Description(); got != "однократно 15.12.2026 в 09:00" {
		t.Fatalf("описание разового: %q", got)
	}
}

func TestNormalizeClock(t *testing.T) {
	ok := map[string]string{
		"9:00":  "09:00",
		"09:00": "09:00",
		"9.00":  "09:00",
		"9-00":  "09:00",
		"9":     "09:00",
		"900":   "09:00",
		"0930":  "09:30",
		"18:5":  "18:05",
	}
	for in, want := range ok {
		got, valid := NormalizeClock(in)
		if !valid || got != want {
			t.Fatalf("%q: получили %q (%v), ожидали %q", in, got, valid, want)
		}
	}

	// Пробелы по краям обрезаются — проверяем отдельной строкой, а не ключом
	// карты: gocritic считает ключ с ведущим пробелом подозрительным.
	const padded = " 8:15"
	if got, valid := NormalizeClock(padded); !valid || got != "08:15" {
		t.Fatalf("%q: получили %q (%v), ожидали 08:15", padded, got, valid)
	}

	bad := []string{"", "  ", "24:00", "09:60", "abc", "9:000", "12345"}
	for _, in := range bad {
		if got, valid := NormalizeClock(in); valid {
			t.Fatalf("%q: ожидали отказ, получили %q", in, got)
		}
	}
}

func TestParseClock(t *testing.T) {
	if hh, mm, ok := ParseClock("07:05"); !ok || hh != 7 || mm != 5 {
		t.Fatalf("07:05: получили %d:%d (%v)", hh, mm, ok)
	}
	for _, in := range []string{"7:05", "07:5", "", "07-05", "0705"} {
		if _, _, ok := ParseClock(in); ok {
			t.Fatalf("%q: строгий разбор должен отказать", in)
		}
	}
}
