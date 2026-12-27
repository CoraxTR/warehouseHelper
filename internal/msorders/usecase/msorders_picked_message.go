// Сообщение к подбору в общий чат: после успешного «Отправить в МС» страница
// открывает диалог, и по нажатой кнопке уходит одна из трёх отметок —
// «{номер} +», «{номер} + {текст}» или «{номер}: зарезервирована сопутка»
// (решение владельца 27.12.2026). Автоматической отметки у Submit больше нет:
// сообщение уходит только по кнопке диалога.
package usecase

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// PickedMessageKind — вид сообщения к подбору (кнопка диалога).
type PickedMessageKind string

const (
	// PickedMessagePlus — «{номер заказа} +» (кнопка «Отправить»).
	PickedMessagePlus PickedMessageKind = "plus"
	// PickedMessageText — «{номер заказа} + {текст}» («Отправить с сообщением»).
	PickedMessageText PickedMessageKind = "text"
	// PickedMessageSoputka — «{номер заказа}: зарезервирована сопутка».
	PickedMessageSoputka PickedMessageKind = "soputka"

	// pickedSoputkaText — фиксированный хвост сообщения о сопутке.
	pickedSoputkaText = "зарезервирована сопутка"
	// pickedTextMaxRunes — предел текста к сообщению: обрезаем, а не отбиваем,
	// чтобы длинная вставка не превращалась в отказ (в чате и так простыня).
	pickedTextMaxRunes = 300
)

// Ошибки диалога сообщения к подбору (400 на клиенте).
var (
	// ErrPickedMessageKind — неизвестный вид сообщения.
	ErrPickedMessageKind = errors.New("неизвестный вид сообщения к подбору")
	// ErrPickedMessageEmptyText — вид «с сообщением», а текста нет.
	ErrPickedMessageEmptyText = errors.New("пустое сообщение к подбору")
	// ErrPickedMessageNoChat — общий чат не подключён (шов не собран).
	ErrPickedMessageNoChat = errors.New("общий чат не подключён")
)

// SendPickedMessage отправляет в общий чат сообщение к подбору заказа.
// Номер заказа сервер читает из МС сам (клиенту не доверяем: страница могла
// устареть). Текст обрезается по пробелам и длине; пустой текст допустим
// только у «+» и «сопутки».
func (uc *UseCase) SendPickedMessage(ctx context.Context, id string, kind PickedMessageKind, text string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrEmptyOrderID
	}

	text = normalizePickedText(text)

	// Вид проверяем до похода в МС: мусорный запрос не должен стоить GET-а.
	switch kind {
	case PickedMessagePlus, PickedMessageSoputka:
	case PickedMessageText:
		if text == "" {
			return ErrPickedMessageEmptyText
		}
	default:
		return ErrPickedMessageKind
	}

	if uc.common == nil {
		return ErrPickedMessageNoChat
	}

	order, _, err := uc.ms.FetchOrderByID(ctx, id)
	if err != nil {
		return fmt.Errorf("picked message order %s: %w", id, err)
	}

	msg := pickedMessageText(order.Name, kind, text)
	if err := uc.common.NotifyCommon(ctx, msg); err != nil {
		return fmt.Errorf("picked message notify %s: %w", id, err)
	}

	return nil
}

// pickedMessageText — текст сообщения в общий чат по виду кнопки. Формат
// «{номер} +» — тот же, что уходил автоматически до диалога (с пробелом перед
// плюсом), чтобы старые отметки в чате читались одинаково с новыми.
func pickedMessageText(orderName string, kind PickedMessageKind, text string) string {
	switch kind {
	case PickedMessageText:
		return orderName + " + " + text
	case PickedMessageSoputka:
		return orderName + ": " + pickedSoputkaText
	case PickedMessagePlus:
		return orderName + " +"
	}

	// Неизвестный вид сюда не доходит (проверен в SendPickedMessage) — но
	// возвращаем «+»: сообщение в чат лучше пустого ответа.
	return orderName + " +"
}

// normalizePickedText — текст к сообщению: переводы строк и табы схлопываются
// в пробелы (сообщение в чате — одна строка), лишние пробелы по краям
// срезаются, слишком длинный текст обрезается по рунам.
func normalizePickedText(text string) string {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return ""
	}
	joined := strings.Join(fields, " ")
	runes := []rune(joined)
	if len(runes) > pickedTextMaxRunes {
		return strings.TrimSpace(string(runes[:pickedTextMaxRunes]))
	}
	return joined
}
