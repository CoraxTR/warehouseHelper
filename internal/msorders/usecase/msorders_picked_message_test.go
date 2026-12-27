package usecase

import (
	"context"
	"errors"
	"testing"
)

// fakeCommon — фейк шва общего чата (CommonNotifier): копит тексты отметок.
type fakeCommon struct {
	texts []string
	err   error
}

func (f *fakeCommon) NotifyCommon(_ context.Context, text string) error {
	f.texts = append(f.texts, text)
	return f.err
}

// pickedUC — usecase диалога «Сообщение к подбору»: заказ detailOrder
// (номер 05685) и фейк общего чата.
func pickedUC() (*fakeOrderDetail, *fakeCommon, *UseCase) {
	fake := &fakeOrderDetail{order: detailOrder()}
	common := &fakeCommon{}
	uc := NewUseCase(fake, submitCatalog(), &fakePicker{}, nil, nil)
	uc.SetCommonNotifier(common)
	return fake, common, uc
}

// Кнопка «Отправить» — «{номер} +».
func TestSendPickedMessagePlus(t *testing.T) {
	_, common, uc := pickedUC()

	if err := uc.SendPickedMessage(context.Background(), "o-1", PickedMessagePlus, ""); err != nil {
		t.Fatalf("SendPickedMessage: %v", err)
	}

	if len(common.texts) != 1 || common.texts[0] != "05685 +" {
		t.Fatalf("сообщения = %v, want [«05685 +»]", common.texts)
	}
}

// Кнопка «Отправить с сообщением» — «{номер} + {текст}»; переводы строк и
// лишние пробелы схлопываются в один пробел.
func TestSendPickedMessageText(t *testing.T) {
	_, common, uc := pickedUC()

	err := uc.SendPickedMessage(context.Background(), "o-1", PickedMessageText, "  вес  2 кг\n в машине ")
	if err != nil {
		t.Fatalf("SendPickedMessage: %v", err)
	}

	if len(common.texts) != 1 || common.texts[0] != "05685 + вес 2 кг в машине" {
		t.Fatalf("сообщения = %v, want [«05685 + вес 2 кг в машине»]", common.texts)
	}
}

// Кнопка «Отправить сопутку» — «{номер}: зарезервирована сопутка».
func TestSendPickedMessageSoputka(t *testing.T) {
	_, common, uc := pickedUC()

	if err := uc.SendPickedMessage(context.Background(), "o-1", PickedMessageSoputka, ""); err != nil {
		t.Fatalf("SendPickedMessage: %v", err)
	}

	if len(common.texts) != 1 || common.texts[0] != "05685: зарезервирована сопутка" {
		t.Fatalf("сообщения = %v, want [«05685: зарезервирована сопутка»]", common.texts)
	}
}

// «Отправить с сообщением» без текста — отказ, в чат ничего не уходит.
func TestSendPickedMessageEmptyText(t *testing.T) {
	_, common, uc := pickedUC()

	err := uc.SendPickedMessage(context.Background(), "o-1", PickedMessageText, "   \n ")
	if !errors.Is(err, ErrPickedMessageEmptyText) {
		t.Fatalf("ошибка = %v, want ErrPickedMessageEmptyText", err)
	}
	if len(common.texts) != 0 {
		t.Fatalf("сообщения = %v, want пусто", common.texts)
	}
}

// Неизвестный вид сообщения — отказ до похода в МС.
func TestSendPickedMessageUnknownKind(t *testing.T) {
	fake, common, uc := pickedUC()

	err := uc.SendPickedMessage(context.Background(), "o-1", PickedMessageKind("что-то"), "текст")
	if !errors.Is(err, ErrPickedMessageKind) {
		t.Fatalf("ошибка = %v, want ErrPickedMessageKind", err)
	}
	if fake.fetchByIDCalls != 0 {
		t.Errorf("МС читался %d раз, want 0: вид проверяется до GET-а", fake.fetchByIDCalls)
	}
	if len(common.texts) != 0 {
		t.Fatalf("сообщения = %v, want пусто", common.texts)
	}
}

// Общий чат не подключён (шов не собран) — понятная ошибка, а не тихий ноль.
func TestSendPickedMessageNoChat(t *testing.T) {
	fake := &fakeOrderDetail{order: detailOrder()}
	uc := NewUseCase(fake, submitCatalog(), &fakePicker{}, nil, nil)

	err := uc.SendPickedMessage(context.Background(), "o-1", PickedMessagePlus, "")
	if !errors.Is(err, ErrPickedMessageNoChat) {
		t.Fatalf("ошибка = %v, want ErrPickedMessageNoChat", err)
	}
}

// МС не отдал заказ (номер не из чего собрать) — сообщение не уходит.
func TestSendPickedMessageMSFetchError(t *testing.T) {
	fake, common, uc := pickedUC()
	fake.orderErr = errors.New("МС недоступен")

	err := uc.SendPickedMessage(context.Background(), "o-1", PickedMessagePlus, "")
	if err == nil {
		t.Fatal("ожидалась ошибка чтения заказа")
	}
	if len(common.texts) != 0 {
		t.Fatalf("сообщения = %v, want пусто", common.texts)
	}
}

// Сбой отправки в Telegram возвращается ошибкой (клиент покажет её в диалоге).
func TestSendPickedMessageNotifyError(t *testing.T) {
	_, common, uc := pickedUC()
	common.err = errors.New("telegram недоступен")

	if err := uc.SendPickedMessage(context.Background(), "o-1", PickedMessagePlus, ""); err == nil {
		t.Fatal("ожидалась ошибка отправки в чат")
	}
}

// Автоматической отметки у самого Submit больше нет: сообщение уходит только
// по кнопке диалога (решение владельца 27.12.2026).
func TestSubmitNoAutoCommonMessage(t *testing.T) {
	fake, o := submitOrder()
	common := &fakeCommon{}
	uc := NewUseCase(fake, submitCatalog(), &fakePicker{}, nil, nil)
	uc.SetCommonNotifier(common)

	if _, err := uc.Submit(context.Background(), o.ID, SubmitRequest{Rows: []SubmitRow{
		{IDs: []string{"pos-2"}, Records: []ScanRecord{{WeightG: 1250, BB: "01102026"}}},
	}}); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	if len(common.texts) != 0 {
		t.Fatalf("сообщения = %v, want пусто (отметка только по кнопке диалога)", common.texts)
	}
}

// Ручное подтверждение веса (SubmitManual) сообщения к подбору не шлёт.
func TestSubmitManualNoCommonMessage(t *testing.T) {
	fake, o := submitOrder()
	common := &fakeCommon{}
	uc := NewUseCase(fake, submitCatalog(), &fakePicker{}, nil, &fakeNotifier{})
	uc.SetCommonNotifier(common)

	if _, err := uc.SubmitManual(context.Background(), o.ID, ManualRequest{Rows: []ManualRow{
		{IDs: []string{"pos-1"}, Qty: 2},
	}}); err != nil {
		t.Fatalf("SubmitManual: %v", err)
	}

	if len(common.texts) != 0 {
		t.Fatalf("сообщения = %v, want пусто", common.texts)
	}
}
