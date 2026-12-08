package domain

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ErrNotificationNotFound — уведомление удалено (правка/удаление по устаревшей
// странице или старой кнопке бота).
var ErrNotificationNotFound = errors.New("уведомление не найдено")

// Уведомления по расписанию: сообщение в чат склада/общий или в личку
// сотруднику. Типы живут в domain, потому что их используют и страница
// раздела «Внутренние задачи» (delivery/http), и сценарии модуля уведомлений,
// и бот.
type NotifScope string

const (
	// NotifScopeShared — общее уведомление склада: ставится на странице
	// хелпера, шлётся в выбранные чаты (склад, общий).
	NotifScopeShared NotifScope = "shared"
	// NotifScopePersonal — личное: ставит сотрудник себе в личке бота,
	// получает только он.
	NotifScopePersonal NotifScope = "personal"
)

// NotifKind — вид расписания.
type NotifKind string

const (
	// NotifKindDaily — каждый день в одно и то же время.
	NotifKindDaily NotifKind = "daily"
	// NotifKindMonthly — в заданные числа месяца (1..31). В коротких месяцах
	// день сдвигается на последний день месяца: 31-е в феврале = 28/29.
	NotifKindMonthly NotifKind = "monthly"
	// NotifKindWeekly — в заданные дни недели (1 = Пн ... 7 = Вс).
	NotifKindWeekly NotifKind = "weekly"
	// NotifKindOnce — один раз: конкретная дата (RunDate) и время. После этой
	// даты уведомление не отправляется; догон на следующий день НЕ делается —
	// напоминание ко вчерашней дате бессмысленно.
	NotifKindOnce NotifKind = "once"
)

// NotifTarget — получатель уведомления.
type NotifTarget string

const (
	// NotifTargetWarehouse — чат склада (TG_WAREHOUSE_CHAT_ID).
	NotifTargetWarehouse NotifTarget = "warehouse"
	// NotifTargetCommon — общий чат (TG_COMMON_CHAT_ID).
	NotifTargetCommon NotifTarget = "common"
	// NotifTargetDM — личка владельца личного уведомления.
	NotifTargetDM NotifTarget = "dm"
)

// NotifTargetState — получатель уведомления и момент последней доставки в него.
type NotifTargetState struct {
	Key        NotifTarget
	LastSentAt time.Time
}

// labelWarehouse — имя чата склада (константа: goconst в CI считает повторы
// по пакету, а та же строка есть у жалоб).
const labelWarehouse = "Склад"

// Label — человеческое имя чата для страницы и бота.
func (t NotifTarget) Label() string {
	switch t {
	case NotifTargetWarehouse:
		return labelWarehouse
	case NotifTargetCommon:
		return "Общий чат"
	case NotifTargetDM:
		return "Личка"
	default:
		return string(t)
	}
}

// Notification — уведомление по расписанию.
type Notification struct {
	ID    int64
	Scope NotifScope
	// OwnerChatID — chat_id владельца личного уведомления; у общего 0.
	OwnerChatID int64
	// OwnerName — снимок имени владельца на момент создания (для лога).
	OwnerName string
	Text      string
	Kind      NotifKind
	// AtTime — время дня «ЧЧ:ММ» по локальным часам склада.
	AtTime string
	// Days — числа месяца (monthly) или дни недели (weekly, 1..7).
	Days []int
	// RunDate — дата разового уведомления (once), только день без времени
	// в локальной зоне склада. У остальных видов nil.
	RunDate   *time.Time
	CreatedAt time.Time
	Targets   []NotifTargetState
}

// SlotFor возвращает момент СЕГОДНЯШНЕГО слота уведомления (в зоне now) и
// ok=false, если сегодня по правилу отправлять нечего. now должен быть в
// локальной зоне склада: часовой пояс модуль не переводит.
//
// Месячное правило: день больше длины месяца сдвигается на последний день
// месяца, поэтому 31-е в феврале — это 28/29; если выбраны 30 и 31, в феврале
// оба дают один и тот же день и сообщение уходит один раз.
func (n Notification) SlotFor(now time.Time) (time.Time, bool) {
	hh, mm, ok := ParseClock(n.AtTime)
	if !ok {
		return time.Time{}, false
	}

	switch n.Kind {
	case NotifKindDaily:
		return dateAt(now, hh, mm), true
	case NotifKindWeekly:
		if !containsInt(n.Days, isoWeekday(now)) {
			return time.Time{}, false
		}
		return dateAt(now, hh, mm), true
	case NotifKindMonthly:
		if !containsInt(EffectiveMonthDays(n.Days, now), now.Day()) {
			return time.Time{}, false
		}
		return dateAt(now, hh, mm), true
	case NotifKindOnce:
		if n.RunDate == nil || !SameDate(*n.RunDate, now) {
			return time.Time{}, false
		}
		return dateAt(now, hh, mm), true
	default:
		return time.Time{}, false
	}
}

// dateAt — день now в заданное время, в зоне now.
func dateAt(now time.Time, hh, mm int) time.Time {
	return time.Date(now.Year(), now.Month(), now.Day(), hh, mm, 0, 0, now.Location())
}

// EffectiveMonthDays — числа месяца с учётом длины месяца: каждое выбранное
// число подрезается до последнего дня месяца, дубли убираются, результат
// отсортирован. Пример: {30, 31} в феврале 2027 → {28}.
func EffectiveMonthDays(days []int, month time.Time) []int {
	last := time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, time.UTC).
		AddDate(0, 1, -1).Day()

	seen := make(map[int]bool, len(days))
	out := make([]int, 0, len(days))
	for _, d := range days {
		if d < 1 {
			continue
		}
		if d > last {
			d = last
		}
		if seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	slices.Sort(out)
	return out
}

// isoWeekday — день недели по ISO: 1 = понедельник ... 7 = воскресенье.
func isoWeekday(t time.Time) int {
	wd := int(t.Weekday())
	if wd == 0 {
		return 7
	}
	return wd
}

// WeekdayLabel — короткое имя дня недели по ISO-номеру (1..7).
func WeekdayLabel(day int) string {
	labels := [...]string{"Пн", "Вт", "Ср", "Чт", "Пт", "Сб", "Вс"}
	if day < 1 || day > len(labels) {
		return ""
	}
	return labels[day-1]
}

// ParseRunDate — дата разового уведомления из текста: «15.12», «15.12.26»,
// «15.12.2026», «2026-12-15». Без года берём текущий год от now; прошедшую
// дату домен не подкручивает — её отсеивает валидация юзкейса.
func ParseRunDate(s string, now time.Time) (time.Time, bool) {
	text := strings.TrimSpace(s)
	for _, layout := range []string{"02.01.2006", "02.01.06", time.DateOnly} {
		if day, err := time.ParseInLocation(layout, text, now.Location()); err == nil {
			return DateOnly(day), true
		}
	}
	if day, err := time.ParseInLocation("02.01", text, now.Location()); err == nil {
		return time.Date(now.Year(), day.Month(), day.Day(), 0, 0, 0, 0, now.Location()), true
	}

	return time.Time{}, false
}

// MonthWeekOffset — сколько пустых клеток стоит перед 1-м числом месяца в
// сетке «Пн..Вс»: нужно, чтобы числа встали под своим днём недели.
func MonthWeekOffset(t time.Time) int {
	first := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())

	return isoWeekday(first) - 1
}

// DateOnly — день без времени в его же зоне: так хранится дата разового
// уведомления (сравнение идёт по календарю, а не по моменту).
func DateOnly(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

// SameDate — один и тот же календарный день в зоне a.
func SameDate(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.In(a.Location()).Date()
	return ay == by && am == bm && ad == bd
}

// RunDateText — дата разового уведомления «ДД.ММ.ГГГГ»; nil — пусто.
func (n Notification) RunDateText() string {
	if n.RunDate == nil {
		return ""
	}
	return n.RunDate.Format("02.01.2006")
}

// Description — расписание словами для страницы и сообщений бота:
// «каждый день в 09:00», «5 и 20 числа в 10:00», «Пн, Чт в 08:30».
func (n Notification) Description() string {
	switch n.Kind {
	case NotifKindOnce:
		if n.RunDate == nil {
			return "дата не выбрана"
		}
		return fmt.Sprintf("однократно %s в %s", n.RunDateText(), n.AtTime)
	case NotifKindDaily:
		return fmt.Sprintf("каждый день в %s", n.AtTime)
	case NotifKindWeekly:
		labels := make([]string, 0, len(n.Days))
		for _, d := range sortedInts(n.Days) {
			if l := WeekdayLabel(d); l != "" {
				labels = append(labels, l)
			}
		}
		if len(labels) == 0 {
			return "дни недели не выбраны"
		}
		return fmt.Sprintf("%s в %s", strings.Join(labels, ", "), n.AtTime)
	case NotifKindMonthly:
		days := sortedInts(n.Days)
		if len(days) == 0 {
			return "числа месяца не выбраны"
		}
		text := fmt.Sprintf("%s в %s", joinDays(days), n.AtTime)
		if days[len(days)-1] > 28 {
			// 29..31 есть не в каждом месяце — предупреждаем тем же текстом,
			// каким это правило работает: сдвиг на последний день месяца.
			text += " (в коротких месяцах — последний день)"
		}
		return text
	default:
		return "расписание не задано"
	}
}

// joinDays — «5 и 20» / «5, 10 и 20» — перечисление чисел по-русски.
func joinDays(days []int) string {
	parts := make([]string, 0, len(days))
	for _, d := range days {
		parts = append(parts, strconv.Itoa(d))
	}
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0] + " числа"
	default:
		return strings.Join(parts[:len(parts)-1], ", ") + " и " + parts[len(parts)-1] + " числа"
	}
}

// sortedInts — копия списка по возрастанию (исходный не меняем).
func sortedInts(list []int) []int {
	out := make([]int, len(list))
	copy(out, list)
	slices.Sort(out)
	return out
}

// containsInt — есть ли число в списке.
func containsInt(list []int, v int) bool {
	return slices.Contains(list, v)
}

// ParseClock разбирает «ЧЧ:ММ» в часы и минуты. Формат строгий: принимается
// ровно две цифры часов и две минуты (значение поля времени из формы и из
// callback-кнопок бота готовит NormalizeClock).
func ParseClock(s string) (hh, mm int, ok bool) {
	hhText, mmText, found := strings.Cut(s, ":")
	if !found || len(hhText) != 2 || len(mmText) != 2 {
		return 0, 0, false
	}
	hh, errH := strconv.Atoi(hhText)
	mm, errM := strconv.Atoi(mmText)
	if errH != nil || errM != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return 0, 0, false
	}
	return hh, mm, true
}

// NormalizeClock приводит ввод человека к «ЧЧ:ММ»: «9:00», «9.00», «9-00»,
// «900», «9» → «09:00». ok=false — разобрать не удалось.
func NormalizeClock(s string) (string, bool) {
	text := strings.TrimSpace(s)
	text = strings.NewReplacer(".", ":", "-", ":", " ", "").Replace(text)

	switch {
	case text == "":
		return "", false
	case !strings.Contains(text, ":"):
		// «9» → 09:00, «900» → 09:00, «0930» → 09:30.
		switch len(text) {
		case 1, 2:
			text += ":00"
		case 3, 4:
			text = strings.Repeat("0", 4-len(text)) + text
			text = text[:2] + ":" + text[2:]
		default:
			return "", false
		}
	default:
		// «09:00» уже с разделителем — проверяем ниже.
	}

	hhText, mmText, found := strings.Cut(text, ":")
	if !found || len(hhText) > 2 || len(mmText) > 2 {
		// «9:000», «123:45» — не время: длина частей ограничена, иначе Atoi
		// съест лишние нули и «9:000» превратится в 09:00.
		return "", false
	}
	hh, errH := strconv.Atoi(hhText)
	mm, errM := strconv.Atoi(mmText)
	if errH != nil || errM != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return "", false
	}
	return fmt.Sprintf("%02d:%02d", hh, mm), true
}
