// Диалог личных уведомлений в личке бота: /start → «Поставить личное
// уведомление» / «Мои уведомления». Шаги идут в ОДНОМ сообщении (правка
// текста и клавиатуры), чтобы чат не засорялся. Личные уведомления видны только
// владельцу: каждый запрос идёт по его chat_id, чужие строки не читаются.
//
// Состояние диалога — в памяти процесса (как lastRunDay у отчётов): рестарт
// теряет незаконченный диалог, а сохранённые уведомления живут в БД. Один
// диалог на чат: новое нажатие «Поставить» затирает прежний черновик.
package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"warehouseHelper/internal/domain"
)

// BotSender — шов бота (реализация: telegram.Notifier): сообщение в личку с
// клавиатурой, правка того же сообщения и ответ на нажатие.
type BotSender interface {
	SendToChat(ctx context.Context, chatID int64, text string, buttons [][]domain.TGButton) (int64, error)
	EditMessage(ctx context.Context, chatID, messageID int64, text string, buttons [][]domain.TGButton) error
	AnswerCallback(ctx context.Context, callbackID string) error
	AnswerCallbackAlert(ctx context.Context, callbackID, text string) error
}

// SetBot подключает диалог к боту (di.go). Без него /start и кнопки — no-op:
// модуль работает (планировщик, страница), просто не отвечает в личке.
func (uc *UseCase) SetBot(bot BotSender) {
	uc.mu.Lock()
	defer uc.mu.Unlock()

	uc.bot = bot
}

// BotCallback — нажатие inline-кнопки, пришедшее из поллера.
type BotCallback struct {
	ID        string
	ChatID    int64
	MessageID int64
	Data      string
}

// Данные кнопок диалога (callback_data). Формат — «nt:<что>», лимит Telegram в
// 64 байта держится с запасом даже у «nt:f:<id>:kind».
const (
	ntPrefix = "nt:"

	ntNew  = "nt:new"  // поставить личное уведомление
	ntList = "nt:list" // мои уведомления

	ntKindDaily   = "nt:k:d" // каждый день
	ntKindWeekly  = "nt:k:w" // дни недели
	ntKindMonthly = "nt:k:m" // дни месяца
	ntKindOnce    = "nt:k:o" // разовое: конкретная дата

	ntDayPrefix = "nt:d:" // переключить день (номер)
	ntDaysDone  = "nt:dd" // дни выбраны
	ntConfirm   = "nt:c"  // сохранить черновик
	ntCancel    = "nt:x"  // отменить диалог
	ntDone      = "nt:ok" // закрыть карточку правки

	ntEditPrefix   = "nt:e:" // карточка правки (id)
	ntFieldPrefix  = "nt:f:" // правка поля: nt:f:<id>:text|kind|time
	ntDeletePrefix = "nt:u:" // удалить (id)
)

// IsNotificationCallback — данные кнопки принадлежат этому модулю (диспетчер
// app.go по этому префиксу отдаёт нажатие сюда).
func IsNotificationCallback(data string) bool {
	return strings.HasPrefix(data, ntPrefix)
}

// draftStep — шаг диалога.
type draftStep int

const (
	stepText    draftStep = iota // ждём текст уведомления
	stepKind                     // ждём периодичность (кнопки)
	stepDays                     // ждём дни (кнопки с галочками)
	stepDate                     // ждём дату разового (ДД.ММ или с годом)
	stepTime                     // ждём время ЧЧ:ММ
	stepConfirm                  // ждём подтверждения (кнопки)
)

// draft — незаконченный диалог одного чата.
type draft struct {
	step    draftStep
	text    string
	kind    domain.NotifKind
	days    []int
	atTime  string
	runDate *time.Time // разовое: конкретная дата

	// editID > 0 — правим существующее уведомление: шаг запущен из карточки
	// правки, по завершении возвращаемся в карточку, а не идём по шагам создания.
	editID    int64
	afterEdit bool

	messageID int64 // сообщение диалога: его и правим на каждом шаге
}

// ---- Вход из бота ----

// HandleStart — /start в личке: приветствие и кнопки. В группах и каналах
// молчит (решение владельца 08.12.2026): личные уведомления ставятся только в
// личке, иначе сотрудник ждал бы напоминание в общем чате.
//
//nolint:revive // isPrivate — свойство апдейта (личка/группа), не режим работы сценария
func (uc *UseCase) HandleStart(ctx context.Context, chatID int64, isPrivate bool) error {
	if uc.bot == nil || !isPrivate {
		return nil
	}
	uc.dropDraft(chatID)

	_, err := uc.bot.SendToChat(ctx, chatID, startText, [][]domain.TGButton{{
		{Text: btnNewNotif, CallbackData: ntNew},
	}, {
		{Text: "Мои уведомления", CallbackData: ntList},
	}})
	return err
}

const startText = "Привет! Я бот склада.\n\n" +
	"Личное уведомление — напоминание, которое придёт только тебе в этот чат: " +
	"каждый день, по дням недели или по числам месяца, в заданное время."

// HandleText — текст сообщения в личке: принимается, только когда диалог ждёт
// текст или время. Возвращает handled=false, если это не наш шаг (тогда
// сообщение разбирают команды приложения).
func (uc *UseCase) HandleText(ctx context.Context, chatID int64, text string) (bool, error) {
	d := uc.draft(chatID)
	if d == nil {
		return false, nil
	}

	switch d.step {
	case stepText:
		return true, uc.takeText(ctx, chatID, d, text)
	case stepDate:
		return true, uc.takeDate(ctx, chatID, d, text)
	case stepTime:
		return true, uc.takeTime(ctx, chatID, d, text)
	case stepKind, stepDays, stepConfirm:
		// Эти шаги ждут кнопку, а не текст.
		return false, nil
	}

	return false, nil
}

// showEditCard — карточка одного уведомления с кнопками правки полей.
func (uc *UseCase) showEditCard(ctx context.Context, chatID, messageID, id int64) error {
	n, err := uc.repo.GetNotification(ctx, id)
	if err != nil {
		return err
	}
	if n == nil || n.Scope != domain.NotifScopePersonal || n.OwnerChatID != chatID {
		return uc.edit(ctx, chatID, messageID, "Уведомление не найдено — возможно, оно удалено.", listRow)
	}

	uc.putDraft(chatID, &draft{
		step:      stepConfirm,
		text:      n.Text,
		kind:      n.Kind,
		days:      n.Days,
		atTime:    n.AtTime,
		editID:    n.ID,
		messageID: messageID,
	})

	return uc.edit(ctx, chatID, messageID, notificationCard(n), cardKeyboard(n.ID))
}

// startFieldEdit — правка одного поля из карточки: дальше идёт только нужный
// шаг, остальные значения остаются как были.
func (uc *UseCase) startFieldEdit(ctx context.Context, cb BotCallback) error {
	id, field, ok := parseFieldCallback(cb.Data)
	if !ok {
		uc.ack(ctx, cb.ID)
		return nil
	}
	d := uc.draft(cb.ChatID)
	if d == nil || d.editID != id {
		uc.ack(ctx, cb.ID)
		return uc.showEditCard(ctx, cb.ChatID, cb.MessageID, id)
	}
	uc.ack(ctx, cb.ID)
	d.afterEdit = true
	d.messageID = cb.MessageID

	switch field {
	case "text":
		d.step = stepText
		uc.putDraft(cb.ChatID, d)

		return uc.edit(ctx, cb.ChatID, d.messageID, "Пришли новый текст уведомления одним сообщением.", cancelRow)
	case "kind":
		d.step = stepKind
		uc.putDraft(cb.ChatID, d)

		return uc.edit(ctx, cb.ChatID, d.messageID, kindPrompt(d), kindKeyboard())
	case "time":
		d.step = stepTime
		uc.putDraft(cb.ChatID, d)

		return uc.edit(ctx, cb.ChatID, d.messageID, "Пришли новое время в формате ЧЧ:ММ.", cancelRow)
	default:
		return nil
	}
}

// deleteOwn — удаление своего уведомления; список перерисовывается сразу.
func (uc *UseCase) deleteOwn(ctx context.Context, cb BotCallback, id int64) error {
	if err := uc.DeleteOwn(ctx, id, cb.ChatID); err != nil {
		uc.alert(ctx, cb.ID, "Не удалось удалить: "+err.Error())
		//nolint:nilerr // отказ показан всплывающим окном, поллер не должен ретраить нажатие
		return nil
	}
	uc.dropDraft(cb.ChatID)
	uc.ack(ctx, cb.ID)

	return uc.showList(ctx, cb.ChatID, cb.MessageID)
}

// showList — «Мои уведомления»: по строке на уведомление и пара кнопок
// «Изменить»/«Удалить». В списке только свои записи (repo фильтрует по chat_id).
func (uc *UseCase) showList(ctx context.Context, chatID, messageID int64) error {
	list, err := uc.repo.ListNotifications(ctx, domain.NotifScopePersonal, chatID)
	if err != nil {
		return err
	}

	return uc.edit(ctx, chatID, messageID, listText(list), listKeyboard(list))
}

// showCardForDraft — после правки поля: карточка собирается из БД, а не из
// черновика (в карточке видно ровно то, что сохранено).
func (uc *UseCase) showCardForDraft(ctx context.Context, chatID int64, d *draft) error {
	n, err := uc.repo.GetNotification(ctx, d.editID)
	if err != nil {
		return err
	}
	if n == nil {
		uc.dropDraft(chatID)
		return uc.edit(ctx, chatID, d.messageID, "Уведомление не найдено — возможно, оно удалено.", listRow)
	}

	d.text, d.kind, d.days, d.atTime = n.Text, n.Kind, n.Days, n.AtTime
	d.step = stepConfirm
	d.afterEdit = false
	uc.putDraft(chatID, d)

	return uc.edit(ctx, chatID, d.messageID, notificationCard(n), cardKeyboard(n.ID))
}

// saveDraft — запись черновика в БД. Личное уведомление всегда принадлежит
// тому, кто ведёт диалог: chat_id берётся из сообщения, не из данных кнопки.
func (uc *UseCase) saveDraft(ctx context.Context, chatID int64, d *draft) error {
	n := domain.Notification{
		ID:          d.editID,
		Scope:       domain.NotifScopePersonal,
		OwnerChatID: chatID,
		Text:        d.text,
		Kind:        d.kind,
		AtTime:      d.atTime,
		Days:        d.days,
		RunDate:     d.runDate,
	}
	if err := uc.Save(ctx, n); err != nil {
		return err
	}
	if d.editID == 0 {
		// Новое уведомление: находим его id по свежему списку, чтобы кнопка
		// «Мои уведомления» вела в карточку, а не в пустоту.
		if list, err := uc.repo.ListNotifications(ctx, domain.NotifScopePersonal, chatID); err == nil && len(list) > 0 {
			d.editID = list[0].ID
		}
	}
	return nil
}

// HandleCallback — нажатие кнопки диалога. Чужие данные — молчание.
func (uc *UseCase) HandleCallback(ctx context.Context, cb BotCallback) error {
	if uc.bot == nil || !IsNotificationCallback(cb.Data) {
		return nil
	}

	switch {
	case cb.Data == ntNew:
		uc.ack(ctx, cb.ID)
		return uc.startCreate(ctx, cb)
	case cb.Data == ntList:
		uc.ack(ctx, cb.ID)
		return uc.showList(ctx, cb.ChatID, cb.MessageID)
	case cb.Data == ntKindDaily:
		return uc.takeKind(ctx, cb, domain.NotifKindDaily)
	case cb.Data == ntKindWeekly:
		return uc.takeKind(ctx, cb, domain.NotifKindWeekly)
	case cb.Data == ntKindMonthly:
		return uc.takeKind(ctx, cb, domain.NotifKindMonthly)
	case cb.Data == ntKindOnce:
		return uc.takeKind(ctx, cb, domain.NotifKindOnce)
	case strings.HasPrefix(cb.Data, ntDayPrefix):
		return uc.toggleDay(ctx, cb)
	case cb.Data == ntDaysDone:
		return uc.daysDone(ctx, cb)
	case cb.Data == ntConfirm:
		return uc.confirmDraft(ctx, cb)
	case cb.Data == ntCancel:
		uc.dropDraft(cb.ChatID)
		uc.ack(ctx, cb.ID)

		return uc.edit(ctx, cb.ChatID, cb.MessageID, "Отменено. Ничего не сохранено.", listRow)
	case cb.Data == ntDone:
		uc.dropDraft(cb.ChatID)
		uc.ack(ctx, cb.ID)

		return uc.showList(ctx, cb.ChatID, cb.MessageID)
	case strings.HasPrefix(cb.Data, ntEditPrefix):
		uc.ack(ctx, cb.ID)
		return uc.showEditCard(ctx, cb.ChatID, cb.MessageID, tailID(cb.Data, ntEditPrefix))
	case strings.HasPrefix(cb.Data, ntFieldPrefix):
		return uc.startFieldEdit(ctx, cb)
	case strings.HasPrefix(cb.Data, ntDeletePrefix):
		return uc.deleteOwn(ctx, cb, tailID(cb.Data, ntDeletePrefix))
	}
	return nil
}

// startCreate — шаг «пришли текст».
func (uc *UseCase) startCreate(ctx context.Context, cb BotCallback) error {
	uc.putDraft(cb.ChatID, &draft{step: stepText, messageID: cb.MessageID})

	return uc.edit(ctx, cb.ChatID, cb.MessageID, fmt.Sprintf(
		"Пришли текст уведомления одним сообщением (до %d символов).", MaxTextLen), cancelRow)
}

// takeText — приняли текст: дальше периодичность (или сразу сохраняем, если
// текст правили из карточки).
func (uc *UseCase) takeText(ctx context.Context, chatID int64, d *draft, raw string) error {
	text := strings.TrimSpace(raw)
	if text == "" || len([]rune(text)) > MaxTextLen {
		return uc.edit(ctx, chatID, d.messageID, fmt.Sprintf(
			"Текст не принял: нужно от 1 до %d символов. Пришли ещё раз.", MaxTextLen), cancelRow)
	}

	d.text = text
	if d.afterEdit {
		if err := uc.saveDraft(ctx, chatID, d); err != nil {
			return uc.edit(ctx, chatID, d.messageID, saveErrorText(err), cancelRow)
		}

		return uc.showCardForDraft(ctx, chatID, d)
	}

	d.step = stepKind
	uc.putDraft(chatID, d)

	return uc.edit(ctx, chatID, d.messageID, kindPrompt(d), kindKeyboard())
}

// takeKind — выбрали периодичность: «каждый день» сразу спрашивает время,
// остальные — дни.
func (uc *UseCase) takeKind(ctx context.Context, cb BotCallback, kind domain.NotifKind) error {
	d := uc.draft(cb.ChatID)
	if d == nil || (d.step != stepKind && d.step != stepDays) {
		uc.ack(ctx, cb.ID)
		return nil
	}
	uc.ack(ctx, cb.ID)
	d.messageID = cb.MessageID
	if d.kind != kind {
		d.days = nil // дни другого вида не переносятся
	}
	d.kind = kind

	if kind == domain.NotifKindDaily {
		d.days = nil
		if d.afterEdit {
			if err := uc.saveDraft(ctx, cb.ChatID, d); err != nil {
				return uc.edit(ctx, cb.ChatID, d.messageID, saveErrorText(err), cancelRow)
			}

			return uc.showCardForDraft(ctx, cb.ChatID, d)
		}
		d.step = stepTime
		uc.putDraft(cb.ChatID, d)

		return uc.edit(ctx, cb.ChatID, d.messageID, timePrompt, cancelRow)
	}

	if kind == domain.NotifKindOnce {
		d.days = nil
		d.step = stepDate
		uc.putDraft(cb.ChatID, d)

		return uc.edit(ctx, cb.ChatID, d.messageID, datePrompt, cancelRow)
	}

	d.step = stepDays
	uc.putDraft(cb.ChatID, d)

	return uc.edit(ctx, cb.ChatID, d.messageID, daysPrompt(d), daysKeyboard(d))
}

// toggleDay — включить/выключить день; клавиатура перерисовывается с галочками.
func (uc *UseCase) toggleDay(ctx context.Context, cb BotCallback) error {
	d := uc.draft(cb.ChatID)
	if d == nil || d.step != stepDays {
		uc.ack(ctx, cb.ID)
		return nil
	}
	day, err := strconv.Atoi(strings.TrimPrefix(cb.Data, ntDayPrefix))
	if err != nil || day < 1 || day > maxDayNumber(d.kind) {
		uc.ack(ctx, cb.ID)
		//nolint:nilerr // мусор в callback_data — не ошибка процесса: кнопка просто игнорируется
		return nil
	}
	uc.ack(ctx, cb.ID)

	d.days = toggleInt(d.days, day)
	d.messageID = cb.MessageID
	uc.putDraft(cb.ChatID, d)

	return uc.edit(ctx, cb.ChatID, d.messageID, daysPrompt(d), daysKeyboard(d))
}

// daysDone — дни выбраны: время (или сохранение правки).
func (uc *UseCase) daysDone(ctx context.Context, cb BotCallback) error {
	d := uc.draft(cb.ChatID)
	if d == nil || d.step != stepDays {
		uc.ack(ctx, cb.ID)
		return nil
	}
	if len(d.days) == 0 {
		uc.alert(ctx, cb.ID, "Выбери хотя бы один день.")
		return nil
	}
	uc.ack(ctx, cb.ID)
	d.messageID = cb.MessageID

	if d.afterEdit {
		if err := uc.saveDraft(ctx, cb.ChatID, d); err != nil {
			return uc.edit(ctx, cb.ChatID, d.messageID, saveErrorText(err), cancelRow)
		}

		return uc.showCardForDraft(ctx, cb.ChatID, d)
	}

	d.step = stepTime
	uc.putDraft(cb.ChatID, d)

	return uc.edit(ctx, cb.ChatID, d.messageID, timePrompt, cancelRow)
}

// takeDate — дата разового из текста: «15.12», «15.12.26», «15.12.2026»,
// «2026-12-15». Прошедшую дату не принимаем — просим с годом.
func (uc *UseCase) takeDate(ctx context.Context, chatID int64, d *draft, raw string) error {
	day, ok := domain.ParseRunDate(raw, uc.now())
	if !ok {
		return uc.edit(ctx, chatID, d.messageID, dateBadText, cancelRow)
	}
	if day.Before(domain.DateOnly(uc.now())) {
		return uc.edit(ctx, chatID, d.messageID, datePastText, cancelRow)
	}
	d.runDate = &day
	if d.afterEdit {
		if err := uc.saveDraft(ctx, chatID, d); err != nil {
			return uc.edit(ctx, chatID, d.messageID, saveErrorText(err), cancelRow)
		}

		return uc.showCardForDraft(ctx, chatID, d)
	}
	d.step = stepTime
	uc.putDraft(chatID, d)

	return uc.edit(ctx, chatID, d.messageID, timePrompt, cancelRow)
}

// takeTime — приняли время: карточка подтверждения (или сохранение правки).
func (uc *UseCase) takeTime(ctx context.Context, chatID int64, d *draft, raw string) error {
	norm, ok := domain.NormalizeClock(raw)
	if !ok {
		return uc.edit(ctx, chatID, d.messageID,
			"Не разобрал время. Пришли в формате ЧЧ:ММ, например 08:30.", cancelRow)
	}

	d.atTime = norm
	if d.afterEdit {
		if err := uc.saveDraft(ctx, chatID, d); err != nil {
			return uc.edit(ctx, chatID, d.messageID, saveErrorText(err), cancelRow)
		}

		return uc.showCardForDraft(ctx, chatID, d)
	}

	d.step = stepConfirm
	uc.putDraft(chatID, d)

	return uc.edit(ctx, chatID, d.messageID, confirmText(d), confirmKeyboard())
}

// confirmDraft — черновик подтверждён: пишем в БД и закрываем диалог.
func (uc *UseCase) confirmDraft(ctx context.Context, cb BotCallback) error {
	d := uc.draft(cb.ChatID)
	if d == nil || d.step != stepConfirm {
		uc.ack(ctx, cb.ID)
		return nil
	}
	uc.ack(ctx, cb.ID)

	if err := uc.saveDraft(ctx, cb.ChatID, d); err != nil {
		return uc.edit(ctx, cb.ChatID, cb.MessageID, saveErrorText(err), cancelRow)
	}
	uc.dropDraft(cb.ChatID)

	return uc.edit(ctx, cb.ChatID, cb.MessageID,
		"Готово. Уведомление сохранено:\n\n"+d.text+"\n\nКогда: "+ScheduleText(d.kind, d.days, d.atTime, d.runDate), listRow)
}

// ---- Черновики и мелкие швы ----

// draft — копия черновика чата: шаги правят копию и кладут обратно
// (putDraft), поэтому указатель не уходит за пределы лока.
func (uc *UseCase) draft(chatID int64) *draft {
	uc.mu.Lock()
	defer uc.mu.Unlock()

	d, ok := uc.drafts[chatID]
	if !ok {
		return nil
	}
	copyDraft := *d
	copyDraft.days = append([]int(nil), d.days...)

	return &copyDraft
}

// putDraft — сохранить черновик чата.
func (uc *UseCase) putDraft(chatID int64, d *draft) {
	uc.mu.Lock()
	defer uc.mu.Unlock()

	stored := *d
	stored.days = append([]int(nil), d.days...)
	uc.drafts[chatID] = &stored
}

// dropDraft — закрыть диалог.
func (uc *UseCase) dropDraft(chatID int64) {
	uc.mu.Lock()
	defer uc.mu.Unlock()

	delete(uc.drafts, chatID)
}

// ack — закрыть «часики» на нажатой кнопке.
func (uc *UseCase) ack(ctx context.Context, callbackID string) {
	if err := uc.bot.AnswerCallback(ctx, callbackID); err != nil {
		slog.Info(fmt.Sprintf("уведомления: ответ на нажатие: %v", err))
	}
}

// alert — ответ на нажатие всплывающим окном (причина отказа).
func (uc *UseCase) alert(ctx context.Context, callbackID, text string) {
	if err := uc.bot.AnswerCallbackAlert(ctx, callbackID, text); err != nil {
		slog.Info(fmt.Sprintf("уведомления: всплывающее окно: %v", err))
	}
}

// edit — правка сообщения диалога; ошибка только в лог: диалог не должен
// разваливаться из-за одного неудавшегося editMessageText.
func (uc *UseCase) edit(ctx context.Context, chatID, messageID int64, text string, buttons [][]domain.TGButton) error {
	if err := uc.bot.EditMessage(ctx, chatID, messageID, text, buttons); err != nil {
		slog.Info(fmt.Sprintf("уведомления: правка сообщения диалога: %v", err))
	}

	return nil
}

// parseFieldCallback разбирает «nt:f:<id>:<field>».
func parseFieldCallback(data string) (id int64, field string, ok bool) {
	rest := strings.TrimPrefix(data, ntFieldPrefix)
	idText, field, ok := strings.Cut(rest, ":")
	if !ok {
		return 0, "", false
	}
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id <= 0 {
		return 0, "", false
	}

	return id, field, true
}

// tailID — id из данных кнопки «префикс + id»; мусор — 0.
func tailID(data, prefix string) int64 {
	id, err := strconv.ParseInt(strings.TrimPrefix(data, prefix), 10, 64)
	if err != nil || id <= 0 {
		return 0
	}

	return id
}

// toggleInt — включить/выключить значение в наборе (дни диалога).
func toggleInt(list []int, v int) []int {
	for i, item := range list {
		if item == v {
			return append(list[:i], list[i+1:]...)
		}
	}

	return append(list, v)
}

// containsIntInt — есть ли значение в наборе.
func containsIntInt(list []int, v int) bool {
	return slices.Contains(list, v)
}

// ---- Тексты и клавиатуры ----

// Тексты кнопок — константами: goconst в CI считает повторы в пакете.
const (
	btnNewNotif = "Поставить личное уведомление"
	btnCancel   = "Отмена"

	// daysPerRow — дней в строке сетки (неделя) и заодно ёмкость строки.
	daysPerRow = 7
)

const (
	timePrompt   = "Во сколько отправлять? Пришли время в формате ЧЧ:ММ, например 08:30."
	datePrompt   = "Какого числа отправить? Пришли дату: ДД.ММ или ДД.ММ.ГГГГ (например 15.12.2026)."
	dateBadText  = "Дату не разобрал. Пришли так: 15.12 или 15.12.2026."
	datePastText = "Эта дата уже прошла. Пришли будущую — лучше с годом: 15.12.2027."

	maxListItems  = 20
	listTextLimit = 60
)

var (
	cancelRow  = [][]domain.TGButton{{{Text: btnCancel, CallbackData: ntCancel}}}
	listRow    = [][]domain.TGButton{{{Text: "Мои уведомления", CallbackData: ntList}}}
	kindRowDef = [][]domain.TGButton{{
		{Text: "Каждый день", CallbackData: ntKindDaily},
	}, {
		{Text: "Дни недели", CallbackData: ntKindWeekly},
		{Text: "Дни месяца", CallbackData: ntKindMonthly},
		{Text: "Разовое", CallbackData: ntKindOnce},
	}, {
		{Text: btnCancel, CallbackData: ntCancel},
	}}
)

// kindKeyboard — общий набор периодичностей (создание и правка).
func kindKeyboard() [][]domain.TGButton { return kindRowDef }

// confirmKeyboard — «Сохранить»/«Отмена» на карточке черновика.
func confirmKeyboard() [][]domain.TGButton {
	return [][]domain.TGButton{{
		{Text: "Сохранить", CallbackData: ntConfirm},
		{Text: btnCancel, CallbackData: ntCancel},
	}}
}

// cardKeyboard — кнопки карточки сохранённого уведомления.
func cardKeyboard(id int64) [][]domain.TGButton {
	base := ntFieldPrefix + strconv.FormatInt(id, 10) + ":"

	return [][]domain.TGButton{
		{{Text: "Текст", CallbackData: base + "text"}},
		{
			{Text: "Периодичность", CallbackData: base + "kind"},
			{Text: "Время", CallbackData: base + "time"},
		},
		{{Text: "Готово", CallbackData: ntDone}},
	}
}

// kindPrompt — вопрос о периодичности с превью текста.
func kindPrompt(d *draft) string {
	return "Текст: «" + d.text + "»\n\nКак часто отправлять?"
}

// daysPrompt — вопрос о днях с уже выбранным набором.
func daysPrompt(d *draft) string {
	if d.kind == domain.NotifKindMonthly {
		return "Выбери числа месяца (можно несколько): " + joinNumbers(d.days)
	}

	return "Выбери дни недели (можно несколько): " + joinWeekdays(d.days)
}

// daysKeyboard — сетка дней с галочками и «Готово».
func daysKeyboard(d *draft) [][]domain.TGButton {
	var rows [][]domain.TGButton
	row := make([]domain.TGButton, 0, daysPerRow)

	maxDay := maxDayNumber(d.kind)
	for day := 1; day <= maxDay; day++ {
		row = append(row, domain.TGButton{Text: dayLabel(d.kind, day, containsIntInt(d.days, day)), CallbackData: ntDayPrefix + strconv.Itoa(day)})
		if len(row) == daysPerRow {
			rows = append(rows, row)
			row = nil
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}

	return append(rows, []domain.TGButton{
		{Text: "Готово", CallbackData: ntDaysDone},
		{Text: btnCancel, CallbackData: ntCancel},
	})
}

// dayLabel — подпись дня в сетке: галочка у выбранного.
//
//nolint:revive // checked — не ветвление логики, а выбор подписи кнопки
func dayLabel(kind domain.NotifKind, day int, checked bool) string {
	label := strconv.Itoa(day)
	if kind == domain.NotifKindWeekly {
		label = domain.WeekdayLabel(day)
	}
	if checked {
		return "✅ " + label
	}

	return label
}

// maxDayNumber — верхняя граница сетки: 31 число или 7 дней недели.
func maxDayNumber(kind domain.NotifKind) int {
	if kind == domain.NotifKindWeekly {
		return 7
	}

	return 31
}

// confirmText — карточка черновика перед сохранением.
func confirmText(d *draft) string {
	return "Проверь уведомление:\n\n" + d.text + "\n\nКогда: " + ScheduleText(d.kind, d.days, d.atTime, d.runDate)
}

// notificationCard — карточка сохранённого уведомления.
func notificationCard(n *domain.Notification) string {
	return "Уведомление " + strconv.FormatInt(n.ID, 10) + "\n\n" + n.Text + "\n\nКогда: " + n.Description()
}

// ScheduleText — расписание словами для карточек и списка (та же фраза, что на
// странице: один источник — domain.Description).
func ScheduleText(kind domain.NotifKind, days []int, atTime string, runDate *time.Time) string {
	n := domain.Notification{Kind: kind, Days: days, AtTime: atTime, RunDate: runDate}

	return n.Description()
}

// listText — «Мои уведомления» одним сообщением.
func listText(list []domain.Notification) string {
	if len(list) == 0 {
		return "Уведомлений пока нет. Поставь первое — напоминание придёт только тебе."
	}

	var b strings.Builder
	b.WriteString("Мои уведомления:\n")
	shown := list
	if len(shown) > maxListItems {
		shown = shown[:maxListItems]
	}
	for i, n := range shown {
		fmt.Fprintf(&b, "\n%d) %s\n   %s", i+1, shortText(n.Text), n.Description())
	}
	if len(list) > len(shown) {
		fmt.Fprintf(&b, "\n\n…и ещё %d.", len(list)-len(shown))
	}

	return b.String()
}

// listKeyboard — по паре кнопок на уведомление плюс «поставить новое».
func listKeyboard(list []domain.Notification) [][]domain.TGButton {
	rows := make([][]domain.TGButton, 0, len(list)+1)
	for i, n := range list {
		if i >= maxListItems {
			break
		}
		num := strconv.Itoa(i + 1)
		id := strconv.FormatInt(n.ID, 10)
		rows = append(rows, []domain.TGButton{
			{Text: "Изменить " + num, CallbackData: ntEditPrefix + id},
			{Text: "Удалить " + num, CallbackData: ntDeletePrefix + id},
		})
	}

	return append(rows, []domain.TGButton{{Text: btnNewNotif, CallbackData: ntNew}})
}

// shortText — текст уведомления одной строкой для списка.
func shortText(text string) string {
	flat := strings.Join(strings.Fields(text), " ")
	if len([]rune(flat)) <= listTextLimit {
		return flat
	}

	return string([]rune(flat)[:listTextLimit]) + "…"
}

// joinNumbers — «5, 20» для подсказки о выбранных числах.
func joinNumbers(days []int) string {
	if len(days) == 0 {
		return "пока ничего не выбрано"
	}
	parts := make([]string, 0, len(days))
	for _, d := range days {
		parts = append(parts, strconv.Itoa(d))
	}

	return strings.Join(parts, ", ")
}

// joinWeekdays — «Пн, Чт» для подсказки о выбранных днях недели.
func joinWeekdays(days []int) string {
	if len(days) == 0 {
		return "пока ничего не выбрано"
	}
	parts := make([]string, 0, len(days))
	for _, d := range days {
		parts = append(parts, domain.WeekdayLabel(d))
	}

	return strings.Join(parts, ", ")
}

// saveErrorText — текст ошибки сохранения для сообщения диалога.
func saveErrorText(err error) string {
	switch {
	case errors.Is(err, ErrNoText):
		return "Текст не может быть пустым. Пришли текст ещё раз."
	case errors.Is(err, ErrTextTooLong):
		return fmt.Sprintf("Текст длиннее %d символов. Пришли короче.", MaxTextLen)
	default:
		return "Не удалось сохранить уведомление. Попробуй ещё раз."
	}
}
