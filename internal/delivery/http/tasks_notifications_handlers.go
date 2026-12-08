package http

import (
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"warehouseHelper/internal/domain"
	nucase "warehouseHelper/internal/notifications/usecase"
)

// Модуль «Уведомления» — страница раздела «Внутренние задачи»: список общих
// уведомлений (склад/общий чат) и форма создания/правки. Личные уведомления
// сотрудник ведёт в боте, на странице их нет: у страницы нет владельца.

// notifActionDelete — действие формы «удалить». Константа: та же строка живёт
// в формах задач и жалоб, а goconst в CI считает повторы по всему пакету.
const notifActionDelete = "delete"

var tasksNotificationsTmpl = template.Must(template.ParseFiles(
	"../internal/delivery/web/templates/tasks_notifications.html",
	"../internal/delivery/web/templates/_nav.html",
))

// notifRow — строка списка общих уведомлений.
type notifRow struct {
	ID       int64
	Text     string
	Schedule string
	Chats    string
}

// notifDayOption — день в сетке формы (дни недели или числа месяца).
type notifDayOption struct {
	Value   int
	Label   string
	Checked bool
}

// notifChannelOption — чат в форме: показываются только подключённые.
type notifChannelOption struct {
	Key     string
	Label   string
	Checked bool
}

// notifForm — состояние формы: заполняется при ошибке валидации и при правке.
// Дни идут строками по 7 — мини-календарь рисуется таблицей без JS-раскладки
// (браузеры склада старые, grid там нет).
type notifForm struct {
	ID      int64
	Text    string
	Kind    string
	AtTime  string
	RunDate string // «2006-01-02» для input[type=date]; пусто у остальных видов
	Weekly  [][]notifDayOption
	Monthly [][]notifDayOption
	Chats   []notifChannelOption
}

// notifPageData — данные страницы.
type notifPageData struct {
	Msg     string
	Error   string
	Rows    []notifRow
	Form    notifForm
	Editing bool
}

// TasksNotifications — «Уведомления»: GET — список и форма (с ?id= — правка),
// POST — сохранение или удаление. После успеха — редирект с сообщением (PRG).
func (h *Handler) TasksNotifications(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		h.tasksNotificationsGet(w, r)
	case http.MethodPost:
		if err := r.ParseForm(); err != nil {
			http.Error(w, "Не удалось прочитать форму.", http.StatusBadRequest)
			return
		}
		h.tasksNotificationsPost(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// tasksNotificationsGet отдаёт страницу: с ?id= — форма заполнена выбранным
// уведомлением, иначе — форма нового.
func (h *Handler) tasksNotificationsGet(w http.ResponseWriter, r *http.Request) {
	data := notifPageData{Msg: r.URL.Query().Get("msg"), Form: h.emptyNotifForm()}

	if raw := r.URL.Query().Get("id"); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			data.Error = "Не удалось определить уведомление."
		} else {
			n, err := h.notifUC.Get(r.Context(), id)
			switch {
			case errors.Is(err, domain.ErrNotificationNotFound):
				data.Error = "Уведомление уже удалено."
			case err != nil:
				slog.Info(fmt.Sprintf("уведомления: правка %d: %v", id, err))
				data.Error = "Не удалось загрузить уведомление."
			default:
				data.Form = h.notifFormFrom(*n)
				data.Editing = true
			}
		}
	}

	h.renderTasksNotifications(w, r, data)
}

// tasksNotificationsPost разбирает действие формы: сохранить или удалить.
func (h *Handler) tasksNotificationsPost(w http.ResponseWriter, r *http.Request) {
	switch r.FormValue("action") {
	case "save":
		n := h.notifFromForm(r)
		if err := h.notifUC.Save(r.Context(), n); err != nil {
			data := notifPageData{Form: h.notifFormFrom(n), Editing: n.ID > 0, Error: notifFormError(err)}
			h.renderTasksNotifications(w, r, data)
			return
		}
		msg := "Уведомление сохранено"
		if n.ID > 0 {
			msg = "Уведомление обновлено"
		}
		h.redirectTasksNotifications(w, r, msg)
	case notifActionDelete:
		id, err := strconv.ParseInt(r.FormValue("id"), 10, 64)
		if err != nil || id <= 0 {
			h.renderTasksNotifications(w, r, notifPageData{Form: h.emptyNotifForm(), Error: "Не удалось определить уведомление."})
			return
		}
		if err := h.notifUC.Delete(r.Context(), id); err != nil {
			slog.Info(fmt.Sprintf("уведомления: удаление %d: %v", id, err))
			h.renderTasksNotifications(w, r, notifPageData{Form: h.emptyNotifForm(), Error: "Не удалось удалить уведомление. Попробуйте ещё раз."})
			return
		}
		h.redirectTasksNotifications(w, r, "Уведомление удалено")
	default:
		h.renderTasksNotifications(w, r, notifPageData{Form: h.emptyNotifForm(), Error: "Неизвестное действие."})
	}
}

// redirectTasksNotifications — возврат на страницу с сообщением (PRG).
func (h *Handler) redirectTasksNotifications(w http.ResponseWriter, r *http.Request, msg string) {
	http.Redirect(w, r, "/tasks/notifications?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

// renderTasksNotifications отдаёт страницу: список общих уведомлений плюс
// форму и сообщение/ошибку.
func (h *Handler) renderTasksNotifications(w http.ResponseWriter, r *http.Request, data notifPageData) {
	list, err := h.notifUC.Shared(r.Context())
	if err != nil {
		slog.Info(fmt.Sprintf("уведомления: список: %v", err))
		http.Error(w, "Не удалось загрузить уведомления.", http.StatusInternalServerError)
		return
	}
	for _, n := range list {
		data.Rows = append(data.Rows, notifRow{
			ID:       n.ID,
			Text:     n.Text,
			Schedule: n.Description(),
			Chats:    notifChatsText(n),
		})
	}

	if err := tasksNotificationsTmpl.Execute(w, data); err != nil {
		slog.Info(fmt.Sprintf("уведомления: рендер страницы: %v", err))
	}
}

// ---- Форма ----

// emptyNotifForm — форма нового уведомления: ежедневно в 09:00, все
// подключённые чаты отмечены.
func (h *Handler) emptyNotifForm() notifForm {
	return notifForm{
		Kind:    string(domain.NotifKindDaily),
		AtTime:  "09:00",
		Weekly:  notifWeeklyOptions(nil),
		Monthly: notifMonthlyOptions(nil, time.Now()),
		Chats:   h.notifChannelOptions(nil),
	}
}

// notifFormFrom — форма по сохранённому уведомлению.
func (h *Handler) notifFormFrom(n domain.Notification) notifForm {
	return notifForm{
		ID:      n.ID,
		Text:    n.Text,
		Kind:    string(n.Kind),
		AtTime:  n.AtTime,
		RunDate: notifRunDateValue(n.RunDate),
		Weekly:  notifWeeklyOptions(n.Days),
		Monthly: notifMonthlyOptions(n.Days, time.Now()),
		Chats:   h.notifChannelOptions(n.Targets),
	}
}

// notifFromForm собирает уведомление из полей формы (общая область видимости).
func (h *Handler) notifFromForm(r *http.Request) domain.Notification {
	n := domain.Notification{
		Scope:  domain.NotifScopeShared,
		Text:   r.FormValue("text"),
		Kind:   domain.NotifKind(r.FormValue("kind")),
		AtTime: r.FormValue("at_time"),
	}
	if id, err := strconv.ParseInt(r.FormValue("id"), 10, 64); err == nil && id > 0 {
		n.ID = id
	}

	// Дни берём из сетки своей периодичности: у «каждый день» и «разового»
	// их нет. Ячейки календаря — это чекбоксы day_week/day_month, протяжка
	// ставит их так же, как одиночный клик.
	switch n.Kind {
	case domain.NotifKindWeekly:
		n.Days = formDays(r.Form["day_week"])
	case domain.NotifKindMonthly:
		n.Days = formDays(r.Form["day_month"])
	case domain.NotifKindDaily, domain.NotifKindOnce:
		n.Days = nil
	default:
		// Неизвестный вид отсеет валидация юзкейса.
	}

	// Дата разового: пустое поле — nil (валидация скажет «укажите дату»).
	if n.Kind == domain.NotifKindOnce {
		if day, err := time.ParseInLocation(time.DateOnly, r.FormValue("run_date"), procLoc); err == nil {
			n.RunDate = &day
		}
	}

	for _, key := range r.Form["chat"] {
		n.Targets = append(n.Targets, domain.NotifTargetState{Key: domain.NotifTarget(key)})
	}
	return n
}

// formDays — значения выбранных чекбоксов сетки дней.
func formDays(values []string) []int {
	days := make([]int, 0, len(values))
	for _, v := range values {
		if d, err := strconv.Atoi(v); err == nil {
			days = append(days, d)
		}
	}
	return days
}

// notifWeeklyOptions — Пн..Вс.
func notifWeeklyOptions(selected []int) [][]notifDayOption {
	row := make([]notifDayOption, 0, 7)
	for day := 1; day <= 7; day++ {
		row = append(row, notifDayOption{
			Value:   day,
			Label:   domain.WeekdayLabel(day),
			Checked: containsDay(selected, day),
		})
	}
	return [][]notifDayOption{row}
}

// notifMonthlyOptions — 1..31.
func notifMonthlyOptions(selected []int, now time.Time) [][]notifDayOption {
	offset := domain.MonthWeekOffset(now)
	rows := make([][]notifDayOption, 0, 6)
	row := make([]notifDayOption, 0, daysPerRow)
	// Пустые клетки до 1-го числа: числа встают под своим днём недели, как в
	// обычном календаре.
	for i := 0; i < offset; i++ {
		row = append(row, notifDayOption{})
	}
	for day := 1; day <= 31; day++ {
		row = append(row, notifDayOption{
			Value:   day,
			Label:   strconv.Itoa(day),
			Checked: containsDay(selected, day),
		})
		if len(row) == daysPerRow {
			rows = append(rows, row)
			row = make([]notifDayOption, 0, daysPerRow)
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	return rows
}

// daysPerRow — ширина мини-календаря: неделя.
const daysPerRow = 7

// notifRunDateValue — дата разового для input[type=date] («2006-01-02»).
func notifRunDateValue(d *time.Time) string {
	if d == nil {
		return ""
	}
	return d.Format(time.DateOnly)
}

// notifChannelOptions — подключённые чаты; отмечены выбранные в уведомлении.
func (h *Handler) notifChannelOptions(selected []domain.NotifTargetState) []notifChannelOption {
	keys := h.notifUC.ConnectedTargets()
	opts := make([]notifChannelOption, 0, len(keys))
	for _, key := range keys {
		checked := false
		for _, t := range selected {
			if t.Key == key {
				checked = true
				break
			}
		}
		opts = append(opts, notifChannelOption{Key: string(key), Label: key.Label(), Checked: checked})
	}
	return opts
}

// notifChatsText — чаты уведомления строкой для списка.
func notifChatsText(n domain.Notification) string {
	labels := make([]string, 0, len(n.Targets))
	for _, t := range n.Targets {
		labels = append(labels, t.Key.Label())
	}
	return strings.Join(labels, ", ")
}

// containsDay — есть ли день в списке.
func containsDay(days []int, day int) bool {
	return slices.Contains(days, day)
}

// notifFormError — текст ошибки формы по ошибке валидации юзкейса.
func notifFormError(err error) string {
	switch {
	case errors.Is(err, nucase.ErrNoText):
		return "Укажите текст уведомления."
	case errors.Is(err, nucase.ErrTextTooLong):
		return fmt.Sprintf("Текст — не длиннее %d символов.", nucase.MaxTextLen)
	case errors.Is(err, nucase.ErrBadTime):
		return "Время — в формате ЧЧ:ММ."
	case errors.Is(err, nucase.ErrNoDays):
		return "Выберите хотя бы один день."
	case errors.Is(err, nucase.ErrBadKind):
		return "Выберите периодичность."
	case errors.Is(err, nucase.ErrNoChats):
		return "Выберите хотя бы один чат."
	default:
		return "Не удалось сохранить уведомление. Попробуйте ещё раз."
	}
}
