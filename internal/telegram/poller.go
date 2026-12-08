package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// CallbackQuery — нажатие inline-кнопки, пришедшее из Bot API.
type CallbackQuery struct {
	// ID — идентификатор callback-запроса: на него обязательно отвечают
	// answerCallbackQuery, иначе Telegram показывает «часики» на кнопке.
	ID string
	// ChatID — чат, в котором находится сообщение с кнопкой
	// (message.chat.id) — сюда шлётся ответ на нажатие.
	ChatID int64
	// MessageID — сообщение с нажатой кнопкой (message.message_id): по нему
	// модуль правит кнопки/текст прямо в сообщении (шаг «кто отметил» у задач).
	MessageID int64
	// Data — callback_data кнопки.
	Data string
}

// CallbackHandler обрабатывает одно нажатие кнопки (диспетчеризует по Data).
type CallbackHandler func(ctx context.Context, cb CallbackQuery) error

// Message — сообщение, пришедшее боту: текст (бот-команда, например /discounts)
// или фото. ChatID — чат отправителя: ответ на команду идёт в него же.
//
// MessageID/ReplyToMessageID/PhotoFileID заполняются у фото: склад присылает
// снимок ОТВЕТОМ на сообщение-запрос позиции, и по
// ReplyToMessageID модуль скидок понимает, к какому блоку рассылки он относится
// (решение владельца 18.10.2026). PhotoFileID — самый крупный размер из
// message.photo (file_id живёт в Telegram, скачивать снимок незачем).
type Message struct {
	ChatID           int64
	Text             string
	MessageID        int64
	ReplyToMessageID int64
	PhotoFileID      string
	// FromUsername/FromName — кто написал (личные уведомления: подпись
	// владельца в карточке правки и в логе). IsPrivate — сообщение из лички:
	// личные уведомления ставятся только там, в группах /start молчит.
	FromUsername string
	FromName     string
	IsPrivate    bool
}

// MessageHandler обрабатывает одно текстовое сообщение (бот-команду).
type MessageHandler func(ctx context.Context, msg Message) error

// Poller принимает апдейты бота через long polling getUpdates. Поллер
// обрабатывает нажатия кнопок (callback_query) и текстовые сообщения
// (message, бот-команды); остальные типы апдейтов пропускает, чтобы не мешать
// остальным частям приложения. Работать должен ровно один поллер на токен
// (второй getUpdates тем же токеном получит 409 Conflict), и нельзя
// одновременно использовать webhook.
type Poller struct {
	httpClient     *http.Client
	apiBaseURL     string
	botToken       string
	handler        CallbackHandler
	messageHandler MessageHandler

	offset int64 // последний обработанный update_id + 1 (курсор апдейтов)
}

// NewPoller создаёт поллер для токена бота. handler вызывается на каждое
// нажатие inline-кнопки.
func NewPoller(botToken string, handler CallbackHandler) *Poller {
	return &Poller{
		httpClient: &http.Client{Timeout: 30 * time.Second},
		apiBaseURL: telegramAPIBase,
		botToken:   botToken,
		handler:    handler,
	}
}

// tgUpdate — минимальная структура апдейта getUpdates (остальные поля не нужны).
type tgUpdate struct {
	UpdateID      int64            `json:"update_id"`
	CallbackQuery *tgCallbackQuery `json:"callback_query"`
	Message       *tgMessage       `json:"message"`
}

type tgCallbackQuery struct {
	ID   string `json:"id"`
	Data string `json:"data"`
	From tgUser `json:"from"`
	Msg  *tgMsg `json:"message"`
}

type tgUser struct {
	ID int64 `json:"id"`
}

type tgMsg struct {
	Chat      *tgChat `json:"chat"`
	MessageID int64   `json:"message_id"`
}

type tgChat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"` // private/group/supergroup/channel
}

// tgFrom — автор сообщения: username и имя нужны личным уведомлениям.
type tgFrom struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
}

// tgMessage — текстовое сообщение боту: chat (куда отвечать) и text (текст
// команды). У сообщений без текста (фото, стикер, файл) поля text нет —
// такие апдейты доходят без текста и обработчику не отдаются.
type tgMessage struct {
	Chat *tgChat `json:"chat"`
	Text string  `json:"text"`
	// MessageID — id сообщения (нужен ответу на фото).
	MessageID int64 `json:"message_id"`
	// ReplyTo — сообщение, ответом на которое пришёл апдейт (так склад отвечает
	// на запрос фото; force_reply у запроса нет — 22.10.2026).
	ReplyTo *tgMsg `json:"reply_to_message"`
	// Photo — размеры снимка от меньшего к большему: берём последний.
	Photo []tgPhotoSize `json:"photo"`
	// From — автор сообщения (у сообщений боту есть всегда).
	From *tgFrom `json:"from"`
}

// chatTypePrivate — тип чата «личка» в Bot API: только там ставятся личные
// уведомления (/start в группах молчит — решение владельца 08.12.2026).
const chatTypePrivate = "private"

// fromName — имя автора для карточки: имя, иначе username, иначе «сотрудник».
func fromName(from *tgFrom) string {
	if from == nil {
		return ""
	}
	if from.FirstName != "" {
		return from.FirstName
	}
	return from.Username
}

// fromUsername — @username автора без собаки (может быть пустым).
func fromUsername(from *tgFrom) string {
	if from == nil {
		return ""
	}
	return from.Username
}

// tgPhotoSize — один размер фото в message.photo.
type tgPhotoSize struct {
	FileID string `json:"file_id"`
}

// tgUpdatesResponse — ответ Bot API на getUpdates.
type tgUpdatesResponse struct {
	OK     bool       `json:"ok"`
	Result []tgUpdate `json:"result"`
}

// Run запускает цикл long polling и блокирует вызывающую горутину:
// каждый цикл запрашивает апдейты (timeout=25 — сервер держит соединение,
// пока не появится апдейт), обрабатывает все callback_query и завершает
// итерацию. Ошибки сети/API логируются, курсор не двигается — апдейты
// будут доставлены повторно. Завершается по отмене ctx.
//
// Курсор offset хранится в памяти: после перезапуска приложения Telegram
// (в пределах 24 ч) может повторить необработанные нажатия — повторная
// обработка безопасна (ответ на кнопку — ещё одна карточка в чате).
func (p *Poller) Run(ctx context.Context) error {
	if p.botToken == "" {
		slog.Info("telegram: поллер не запущен: токен бота не настроен")
		return nil
	}

	for {
		updates, err := p.getUpdates(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			slog.Info(fmt.Sprintf("telegram: getUpdates: %v", err))
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(3 * time.Second): // пауза перед ретраем, чтобы не долбить API
			}
			continue
		}

		for _, u := range updates {
			p.dispatch(ctx, u)
			// Курсор двигается по КАЖДОМУ апдейту, включая пропущенные (не наше
			// событие): иначе Telegram будет отдавать пропущенный апдейт в каждом
			// следующем getUpdates, и поллер застрянет на нём навсегда.
			p.offset = u.UpdateID + 1
		}
	}
}

// SetMessageHandler подключает шов «текстовое сообщение боту» (бот-команды,
// например /discounts): связка — в di.go, как у остальных швов. Ни один шов не
// выставляется на ходу, поэтому поле пишется на сборке, а не в работающем
// цикле поллера. nil — команды не подключены, сообщения игнорируются.
func (p *Poller) SetMessageHandler(h MessageHandler) {
	p.messageHandler = h
}

// dispatch направляет один апдейт своему обработчику: нажатие кнопки —
// CallbackHandler, текстовое сообщение — MessageHandler; прочие типы апдейтов
// (правки, реакции, участники) пропускаются.
func (p *Poller) dispatch(ctx context.Context, u tgUpdate) {
	switch {
	case u.CallbackQuery != nil:
		p.handle(ctx, u)
	case u.Message != nil:
		p.handleMessage(ctx, u)
	default:
		// прочие типы апдейтов (правки, реакции, участники) пропускаем
	}
}

// handle обрабатывает одно нажатие кнопки. Ошибка обработчика логируется:
// курсор апдейтов уже сдвинут вызывающим, повторной доставки не будет.
func (p *Poller) handle(ctx context.Context, u tgUpdate) {
	cb := u.CallbackQuery
	if cb.ID == "" || cb.Msg == nil || cb.Msg.Chat == nil {
		slog.Info("telegram: callback_query без id/чата, пропущен")
		return
	}

	query := CallbackQuery{
		ID:        cb.ID,
		ChatID:    cb.Msg.Chat.ID,
		MessageID: cb.Msg.MessageID,
		Data:      cb.Data,
	}
	if err := p.handler(ctx, query); err != nil {
		slog.Info(fmt.Sprintf("telegram: обработка callback %q: %v", cb.Data, err))
	}
}

// handleMessage отдаёт сообщение обработчику бот-команд: текст команды или фото
// (склад отвечает снимком на запрос позиции). Стикеры, служебные апдейты и
// сообщения без чата пропускаются: отвечать некуда или модулю они не нужны.
// Обработчика нет — сообщение игнорируется (штатно: команды не подключены).
// Ошибка обработчика логируется: курсор апдейтов уже сдвинут вызывающим,
// повторной доставки не будет.
func (p *Poller) handleMessage(ctx context.Context, u tgUpdate) {
	msg := u.Message
	if msg.Chat == nil {
		return
	}
	photo := ""
	if len(msg.Photo) > 0 {
		photo = msg.Photo[len(msg.Photo)-1].FileID
	}
	if msg.Text == "" && photo == "" {
		return
	}
	if p.messageHandler == nil {
		return
	}
	out := Message{
		ChatID:       msg.Chat.ID,
		Text:         msg.Text,
		MessageID:    msg.MessageID,
		PhotoFileID:  photo,
		IsPrivate:    msg.Chat.Type == chatTypePrivate,
		FromUsername: fromUsername(msg.From),
		FromName:     fromName(msg.From),
	}
	if msg.ReplyTo != nil {
		out.ReplyToMessageID = msg.ReplyTo.MessageID
	}
	if err := p.messageHandler(ctx, out); err != nil {
		slog.Info(fmt.Sprintf("telegram: обработка сообщения чата %d: %v", msg.Chat.ID, err))
	}
}

// getUpdates делает один long-poll запрос и возвращает апдейты,
// накопленные с последнего обработанного update_id.
func (p *Poller) getUpdates(ctx context.Context) ([]tgUpdate, error) {
	url := fmt.Sprintf("%s/bot%s/getUpdates?timeout=25&offset=%d",
		p.apiBaseURL, p.botToken, p.offset)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			slog.Error(fmt.Sprintf("telegram: close getUpdates body: %v", err))
		}
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("telegram API returned %s: %s", resp.Status, string(body))
	}

	var parsed tgUpdatesResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("decode getUpdates response: %w", err)
	}
	if !parsed.OK {
		return nil, errors.New("getUpdates ok=false")
	}
	return parsed.Result, nil
}
