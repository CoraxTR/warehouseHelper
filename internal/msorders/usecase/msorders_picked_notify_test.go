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

// Успешный подбор заказа: в общий чат уходит ровно одна отметка
// «{номер заказа} +» (решение владельца 27.12.2026).
func TestSubmitNotifiesCommonPicked(t *testing.T) {
	fake, o := submitOrder()
	common := &fakeCommon{}
	uc := NewUseCase(fake, submitCatalog(), &fakePicker{}, nil, nil)
	uc.SetCommonNotifier(common)

	if _, err := uc.Submit(context.Background(), o.ID, SubmitRequest{Rows: []SubmitRow{
		{IDs: []string{"pos-2"}, Records: []ScanRecord{{WeightG: 1250, BB: "01102026"}}},
	}}); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	if len(common.texts) != 1 {
		t.Fatalf("отметок в общий чат %d, want 1: %v", len(common.texts), common.texts)
	}
	if common.texts[0] != "05685 +" {
		t.Errorf("текст отметки = %q, want %q", common.texts[0], "05685 +")
	}
}

// Подбор без единого скана (все активные строки уходят заглушками 0,0001) —
// всё равно плюс: заказ подбирался, МС его принял.
func TestSubmitNotifyEmptyPickStillPlus(t *testing.T) {
	fake, o := submitOrder()
	common := &fakeCommon{}
	uc := NewUseCase(fake, submitCatalog(), &fakePicker{}, nil, nil)
	uc.SetCommonNotifier(common)

	if _, err := uc.Submit(context.Background(), o.ID, SubmitRequest{}); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	if len(common.texts) != 1 || common.texts[0] != "05685 +" {
		t.Fatalf("отметки = %v, want [«05685 +»]", common.texts)
	}
}

// МС не принял заказ (ошибка PUT) — отметки в общий чат нет.
func TestSubmitNoNotifyWhenPutFailed(t *testing.T) {
	fake, o := submitOrder()
	fake.putErr = errors.New("МС недоступен")
	common := &fakeCommon{}
	uc := NewUseCase(fake, submitCatalog(), &fakePicker{}, nil, nil)
	uc.SetCommonNotifier(common)

	if _, err := uc.Submit(context.Background(), o.ID, SubmitRequest{Rows: []SubmitRow{
		{IDs: []string{"pos-2"}, Records: []ScanRecord{{WeightG: 1250, BB: "01102026"}}},
	}}); err == nil {
		t.Fatal("Submit: ожидалась ошибка PUT")
	}

	if len(common.texts) != 0 {
		t.Fatalf("отметки = %v, want пусто (МС заказ не принял)", common.texts)
	}
}

// Ручное подтверждение веса не плюсуется (решение владельца 27.12.2026):
// это не подбор.
func TestSubmitManualNoCommonNotify(t *testing.T) {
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
		t.Fatalf("отметки = %v, want пусто (ручное подтверждение не плюсуется)", common.texts)
	}
}

// Сбой отправки отметки не валит подбор: заказ в МС уже обновлён.
func TestSubmitCommonNotifyErrorDoesNotFail(t *testing.T) {
	fake, o := submitOrder()
	common := &fakeCommon{err: errors.New("telegram недоступен")}
	uc := NewUseCase(fake, submitCatalog(), &fakePicker{}, nil, nil)
	uc.SetCommonNotifier(common)

	if _, err := uc.Submit(context.Background(), o.ID, SubmitRequest{Rows: []SubmitRow{
		{IDs: []string{"pos-2"}, Records: []ScanRecord{{WeightG: 1250, BB: "01102026"}}},
	}}); err != nil {
		t.Fatalf("Submit: %v (сбой отметки не должен валить подбор)", err)
	}
	if len(common.texts) != 1 {
		t.Fatalf("отметок %d, want 1", len(common.texts))
	}
}
