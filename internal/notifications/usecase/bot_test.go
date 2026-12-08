package usecase

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"warehouseHelper/internal/domain"
)

// Подделка бота: запоминает отправленное и отредактированное, чтобы проверять
// диалог без сети.
type fakeBot struct {
	sent   []botMessage
	edits  []botMessage
	acks   []string
	alerts []string
	nextID int64
}

type botMessage struct {
	chatID    int64
	messageID int64
	text      string
	buttons   [][]domain.TGButton
}

func (b *fakeBot) SendToChat(_ context.Context, chatID int64, text string, buttons [][]domain.TGButton) (int64, error) {
	b.nextID++
	b.sent = append(b.sent, botMessage{chatID: chatID, messageID: b.nextID, text: text, buttons: buttons})

	return b.nextID, nil
}

func (b *fakeBot) EditMessage(_ context.Context, chatID, messageID int64, text string, buttons [][]domain.TGButton) error {
	b.edits = append(b.edits, botMessage{chatID: chatID, messageID: messageID, text: text, buttons: buttons})

	return nil
}

func (b *fakeBot) AnswerCallback(_ context.Context, callbackID string) error {
	b.acks = append(b.acks, callbackID)

	return nil
}

func (b *fakeBot) AnswerCallbackAlert(_ context.Context, _, text string) error {
	b.alerts = append(b.alerts, text)

	return nil
}

// lastEdit — текст последней правки сообщения диалога.
func (b *fakeBot) lastEdit() string {
	if len(b.edits) == 0 {
		return ""
	}

	return b.edits[len(b.edits)-1].text
}

// hasButton — есть ли кнопка с такими данными в последнем показанном сообщении
// (свежая правка, а если правок не было — свежая отправка).
func (b *fakeBot) hasButton(data string) bool {
	var last botMessage
	switch {
	case len(b.edits) > 0:
		last = b.edits[len(b.edits)-1]
	case len(b.sent) > 0:
		last = b.sent[len(b.sent)-1]
	default:
		return false
	}
	for _, row := range last.buttons {
		for _, btn := range row {
			if btn.CallbackData == data {
				return true
			}
		}
	}

	return false
}

// press — нажатие кнопки диалога.
//
//nolint:unparam // chatID в тестах всегда 777: диалог проверяем с одной личкой
func press(t *testing.T, uc *UseCase, chatID, messageID int64, data string) {
	t.Helper()
	if err := uc.HandleCallback(context.Background(), BotCallback{ID: "cb-" + data, ChatID: chatID, MessageID: messageID, Data: data}); err != nil {
		t.Fatalf("нажатие %q: %v", data, err)
	}
}

// newBotUC — юзкейс с подделками бота и репозитория (часы — фиксированные).
func newBotUC(t *testing.T) (*UseCase, *fakeRepo, *fakeBot) {
	t.Helper()
	repo := newFakeRepo()
	bot := &fakeBot{}
	uc := New(repo, &fakeNotifier{})
	uc.SetBot(bot)
	uc.now = func() time.Time { return time.Date(2026, time.December, 8, 10, 0, 0, 0, mskZone) }

	return uc, repo, bot
}

// TestStartOnlyInPrivate — /start в группе молчит: личные уведомления ставятся
// только в личке бота (решение владельца 08.12.2026).
func TestStartOnlyInPrivate(t *testing.T) {
	uc, _, bot := newBotUC(t)

	if err := uc.HandleStart(context.Background(), -100500, false); err != nil {
		t.Fatal(err)
	}
	if len(bot.sent) != 0 {
		t.Fatalf("в группе бот ответил: %+v", bot.sent)
	}

	if err := uc.HandleStart(context.Background(), 777, true); err != nil {
		t.Fatal(err)
	}
	if len(bot.sent) != 1 {
		t.Fatalf("в личке ждали приветствие, отправили %d", len(bot.sent))
	}
	if !bot.hasButton(ntNew) || !bot.hasButton(ntList) {
		t.Fatalf("в приветствии нет кнопок: %+v", bot.sent[0].buttons)
	}
}

// TestCreateDailyFlow — полный путь: текст → «каждый день» → время → подтверждение.
func TestCreateDailyFlow(t *testing.T) {
	uc, _, bot := newBotUC(t)
	ctx := context.Background()
	const chat = int64(777)

	if err := uc.HandleStart(ctx, chat, true); err != nil {
		t.Fatal(err)
	}
	press(t, uc, chat, 10, ntNew)
	if !strings.Contains(bot.lastEdit(), "текст") {
		t.Fatalf("после «Поставить» ждали запрос текста: %q", bot.lastEdit())
	}

	say(t, uc, chat, "Полить цветы")
	if !bot.hasButton(ntKindDaily) {
		t.Fatalf("после текста ждали выбор периодичности: %+v", bot.edits[len(bot.edits)-1])
	}

	press(t, uc, chat, 10, ntKindDaily)
	if !strings.Contains(bot.lastEdit(), "ЧЧ:ММ") {
		t.Fatalf("после «каждый день» ждали запрос времени: %q", bot.lastEdit())
	}

	say(t, uc, chat, "9-30")
	if !bot.hasButton(ntConfirm) {
		t.Fatalf("после времени ждали карточку: %+v", bot.edits[len(bot.edits)-1])
	}
	if !strings.Contains(bot.lastEdit(), "каждый день в 09:30") {
		t.Fatalf("в карточке нет расписания: %q", bot.lastEdit())
	}

	press(t, uc, chat, 10, ntConfirm)
	list, err := uc.Mine(ctx, chat)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("сохранили %d уведомлений", len(list))
	}
	got := list[0]
	if got.OwnerChatID != chat || got.Kind != domain.NotifKindDaily || got.AtTime != "09:30" || got.Text != "Полить цветы" {
		t.Fatalf("уведомление собрано неверно: %+v", got)
	}
	if len(got.Targets) != 1 || got.Targets[0].Key != domain.NotifTargetDM {
		t.Fatalf("получатель личного: %+v", got.Targets)
	}
}

// TestCreateOnceFlow — «Разовое»: дата обязательна, дальше время, сохранение с
// датой. Прошедшую дату диалог не принимает и ждёт новую.
func TestCreateOnceFlow(t *testing.T) {
	uc, repo, bot := newBotUC(t)
	ctx := context.Background()
	const chat = int64(777)

	if err := uc.HandleStart(ctx, chat, true); err != nil {
		t.Fatal(err)
	}
	press(t, uc, chat, 10, "nt:new")
	say(t, uc, chat, "Оплатить счёт")
	press(t, uc, chat, 10, "nt:k:o")

	// Прошедшая дата: диалог остаётся на шаге даты.
	say(t, uc, chat, "01.01.2020")
	if _, err := uc.HandleText(ctx, chat, "15.12.2027"); err != nil {
		t.Fatal(err)
	}
	say(t, uc, chat, "10:00")
	press(t, uc, chat, 10, "nt:c")

	list, err := uc.Mine(ctx, chat)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("уведомлений %d, ожидали 1", len(list))
	}
	n := list[0]
	if n.Kind != domain.NotifKindOnce || n.RunDate == nil {
		t.Fatalf("вид %q, дата %v — ожидали разовое с датой", n.Kind, n.RunDate)
	}
	if got := n.RunDate.Format("02.01.2006"); got != "15.12.2027" {
		t.Fatalf("дата %s, ожидали 15.12.2027", got)
	}
	if n.AtTime != "10:00" {
		t.Fatalf("время %s, ожидали 10:00", n.AtTime)
	}
	_ = repo
	_ = bot
}

// TestWrongTimeKeepsDialog — кривое время не роняет шаг: диалог ждёт время снова.
func TestWrongTimeKeepsDialog(t *testing.T) {
	uc, _, bot := newBotUC(t)
	ctx := context.Background()
	const chat = int64(777)

	if err := uc.HandleStart(ctx, chat, true); err != nil {
		t.Fatal(err)
	}
	press(t, uc, chat, 10, ntNew)
	say(t, uc, chat, "Напоминание")
	press(t, uc, chat, 10, ntKindDaily)
	say(t, uc, chat, "25:99")
	if !strings.Contains(bot.lastEdit(), "ЧЧ:ММ") {
		t.Fatalf("на кривое время ждали повторный запрос: %q", bot.lastEdit())
	}
	if saved, err := uc.Mine(ctx, chat); err != nil || len(saved) != 0 {
		t.Fatalf("кривое время сохранилось: %v %v", saved, err)
	}
}

// TestWeeklyDaysToggle — дни недели набираются кнопками, повторное нажатие
// снимает галочку, «Готово» ведёт к времени.
func TestWeeklyDaysToggle(t *testing.T) {
	uc, _, bot := newBotUC(t)
	ctx := context.Background()
	const chat = int64(777)

	if err := uc.HandleStart(ctx, chat, true); err != nil {
		t.Fatal(err)
	}
	press(t, uc, chat, 10, ntNew)
	say(t, uc, chat, "Проверить сроки")
	press(t, uc, chat, 10, ntKindWeekly)

	press(t, uc, chat, 10, ntDayPrefix+"1")
	press(t, uc, chat, 10, ntDayPrefix+"3")
	press(t, uc, chat, 10, ntDayPrefix+"3") // сняли галочку
	press(t, uc, chat, 10, ntDaysDone)
	if !strings.Contains(bot.lastEdit(), "ЧЧ:ММ") {
		t.Fatalf("после дней ждали время: %q", bot.lastEdit())
	}
	say(t, uc, chat, "08:15")
	press(t, uc, chat, 10, ntConfirm)

	list, err := uc.Mine(ctx, chat)
	if err != nil || len(list) != 1 {
		t.Fatalf("сохранили: %v %v", list, err)
	}
	if list[0].Kind != domain.NotifKindWeekly || len(list[0].Days) != 1 || list[0].Days[0] != 1 {
		t.Fatalf("дни недели: %+v", list[0])
	}
}

// TestListOnlyOwnAndDelete — список показывает только уведомления этого чата,
// удаление убирает строку.
func TestListOnlyOwnAndDelete(t *testing.T) {
	uc, repo, bot := newBotUC(t)
	ctx := context.Background()
	now := uc.now()

	mine, err := repo.CreateNotification(ctx, domain.Notification{
		Scope: domain.NotifScopePersonal, OwnerChatID: 777, Text: "Моё напоминание",
		Kind: domain.NotifKindDaily, AtTime: "09:00",
		Targets: []domain.NotifTargetState{{Key: domain.NotifTargetDM}},
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateNotification(ctx, domain.Notification{
		Scope: domain.NotifScopePersonal, OwnerChatID: 888, Text: "Чужое напоминание",
		Kind: domain.NotifKindDaily, AtTime: "10:00",
		Targets: []domain.NotifTargetState{{Key: domain.NotifTargetDM}},
	}, now); err != nil {
		t.Fatal(err)
	}

	press(t, uc, 777, 10, ntList)
	if !strings.Contains(bot.lastEdit(), "Моё напоминание") || strings.Contains(bot.lastEdit(), "Чужое") {
		t.Fatalf("список не свой: %q", bot.lastEdit())
	}

	press(t, uc, 777, 10, ntDeletePrefix+strconv.FormatInt(mine, 10))
	if left, err := uc.Mine(ctx, 777); err != nil || len(left) != 0 {
		t.Fatalf("после удаления: %v %v", left, err)
	}
	if left, err := uc.Mine(ctx, 888); err != nil || len(left) != 1 {
		t.Fatalf("чужое уведомление пострадало: %v %v", left, err)
	}
}

// TestEditTextKeepsSchedule — правка текста из карточки не трогает расписание.
func TestEditTextKeepsSchedule(t *testing.T) {
	uc, repo, _ := newBotUC(t)
	ctx := context.Background()
	now := uc.now()

	id, err := repo.CreateNotification(ctx, domain.Notification{
		Scope: domain.NotifScopePersonal, OwnerChatID: 777, Text: "Старый текст",
		Kind: domain.NotifKindDaily, AtTime: "07:45",
		Targets: []domain.NotifTargetState{{Key: domain.NotifTargetDM}},
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	press(t, uc, 777, 10, ntEditPrefix+strconv.FormatInt(id, 10))
	press(t, uc, 777, 10, ntFieldPrefix+strconv.FormatInt(id, 10)+":text")
	say(t, uc, 777, "Новый текст")

	list, err := uc.Mine(ctx, 777)
	if err != nil || len(list) != 1 {
		t.Fatalf("после правки: %v %v", list, err)
	}
	got := list[0]
	if got.Text != "Новый текст" || got.Kind != domain.NotifKindDaily || got.AtTime != "07:45" {
		t.Fatalf("правка сломала расписание: %+v", got)
	}
}

// say — текстовое сообщение в диалоге.
//
//nolint:unparam // chatID в тестах всегда 777: диалог проверяем с одной личкой
func say(t *testing.T, uc *UseCase, chatID int64, text string) {
	t.Helper()
	handled, err := uc.HandleText(context.Background(), chatID, text)
	if err != nil {
		t.Fatalf("сообщение %q: %v", text, err)
	}
	if !handled {
		t.Fatalf("сообщение %q не попало в диалог", text)
	}
}
