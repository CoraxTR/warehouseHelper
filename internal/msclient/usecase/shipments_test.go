package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"warehouseHelper/internal/cz2"
	"warehouseHelper/internal/domain"
	"warehouseHelper/internal/msclient/client"
)

// stubShipmentClient — заглушка OrderShipmentClient для тестов.
type stubShipmentClient struct {
	state       *client.MSOrderShipmentState
	stateErr    error
	template    json.RawMessage
	templateErr error
	createErr   error

	demandPositions    []client.MSDemandPosition
	demandPositionsErr error
	retireErr          error

	templateCalls     int
	createCalls       int
	lastCreatePayload json.RawMessage
	positionCodes     [][3]string // demandID, positionID, codes joined
	descriptions      []string
	retireGroups      []string
	retirePositions   map[string][]client.RetirePosition
}

// Компиляционная проверка: стаб реализует OrderShipmentClient.
var _ OrderShipmentClient = (*stubShipmentClient)(nil)

func (s *stubShipmentClient) FetchOrderShipmentState(_ context.Context, _ string) (*client.MSOrderShipmentState, error) {
	return s.state, s.stateErr
}

func (s *stubShipmentClient) FetchDemandNewTemplate(_ context.Context, _ string) (json.RawMessage, error) {
	s.templateCalls++

	return s.template, s.templateErr
}

func (s *stubShipmentClient) CreateDemand(_ context.Context, template json.RawMessage) (*client.MSDemandRef, error) {
	s.createCalls++
	s.lastCreatePayload = template
	if s.createErr != nil {
		return nil, s.createErr
	}

	return &client.MSDemandRef{ID: "demand-1", Name: "0519"}, nil
}

func (s *stubShipmentClient) FetchDemandPositions(_ context.Context, _ string) ([]client.MSDemandPosition, error) {
	return s.demandPositions, s.demandPositionsErr
}

func (s *stubShipmentClient) SetDemandPositionTrackingCodes(_ context.Context, demandID, positionID string, codes []string) error {
	s.positionCodes = append(s.positionCodes, [3]string{demandID, positionID, strings.Join(codes, ",")})

	return nil
}

func (s *stubShipmentClient) UpdateDemandDescription(_ context.Context, _, description string) error {
	s.descriptions = append(s.descriptions, description)

	return nil
}

func (s *stubShipmentClient) CreateRetireOrder(_ context.Context, trackingType string, positions []client.RetirePosition) (string, error) {
	if s.retireErr != nil {
		return "", s.retireErr
	}
	if s.retirePositions == nil {
		s.retirePositions = make(map[string][]client.RetirePosition)
	}
	s.retireGroups = append(s.retireGroups, trackingType)
	s.retirePositions[trackingType] = positions

	return fmt.Sprintf("0007%d", len(s.retireGroups)), nil
}

// stubWarehouseNotifier — заглушка WarehouseNotifier, копит сообщения/кнопки.
type stubWarehouseNotifier struct {
	messages      []string
	sent          []string
	buttons       [][]domain.TGButton
	nextMessageID int64
	deleted       [][2]int64
	answered      []string
}

func (s *stubWarehouseNotifier) NotifyWarehouse(text string) error {
	s.messages = append(s.messages, text)

	return nil
}

func (s *stubWarehouseNotifier) SendWarehouseButtons(_ context.Context, text string, rows [][]domain.TGButton) (chatID, messageID int64, err error) {
	s.sent = append(s.sent, text)
	s.buttons = append(s.buttons, rows...)
	s.nextMessageID++
	if s.nextMessageID == 0 {
		s.nextMessageID = 1
	}

	return 100, s.nextMessageID, nil
}

func (s *stubWarehouseNotifier) AnswerCallback(_ context.Context, id string) error {
	s.answered = append(s.answered, id)

	return nil
}

func (s *stubWarehouseNotifier) DeleteMessage(_ context.Context, chatID, messageID int64) error {
	s.deleted = append(s.deleted, [2]int64{chatID, messageID})

	return nil
}

// stubCZ2Marking — заглушка состояния маркировки заказа.
type stubCZ2Marking struct {
	state cz2.OrderCodes
	err   error
}

func (s *stubCZ2Marking) MarkedOrderState(_ context.Context, _ string) (cz2.OrderCodes, error) {
	return s.state, s.err
}

// stubNotices — in-memory хранилище уведомлений «нет кодов ЧЗ».
type stubNotices struct {
	items map[string]cz2.ShipNotice
}

func newStubNotices() *stubNotices {
	return &stubNotices{items: make(map[string]cz2.ShipNotice)}
}

func (s *stubNotices) SaveCZ2ShipNotice(_ context.Context, n cz2.ShipNotice) error {
	s.items[n.OrderID] = n

	return nil
}

func (s *stubNotices) CZ2ShipNotice(_ context.Context, orderID string) (cz2.ShipNotice, bool, error) {
	n, ok := s.items[orderID]

	return n, ok, nil
}

func (s *stubNotices) DeleteCZ2ShipNotice(_ context.Context, orderID string) error {
	delete(s.items, orderID)

	return nil
}

// markedOrder — маркированный заказ: икра (SEAFOOD, 1 шт) и соус (GROCERY, 2 шт).
func markedOrder() cz2.OrderCodes {
	return cz2.OrderCodes{
		Order: cz2.Order{
			ID:   "order-1",
			Name: "19191",
			Positions: []cz2.MarkedPosition{
				{ProductID: "p-ikra", Name: "Икра", Qty: 1, TrackingType: "SEAFOOD"},
				{ProductID: "p-sous", Name: "Соус", Qty: 2, TrackingType: "GROCERY"},
			},
		},
		Codes: []cz2.Code{
			{ProductID: "p-ikra", Code: "0104620018540563215KiSsk91EE1292sUFg="},
			{ProductID: "p-sous", Code: "0100810020931822215U6gY2?N-mQUA93CMa0"},
			{ProductID: "p-sous", Code: "0100810020931822215TkkYiNbInt=o93XXSs"},
		},
	}
}

const markedTemplate = `{"positions":{"rows":[
	{"assortment":{"meta":{"href":"https://api.moysklad.ru/api/remap/1.2/entity/product/p-ikra"}},"quantity":1},
	{"assortment":{"meta":{"href":"https://api.moysklad.ru/api/remap/1.2/entity/product/p-sous"}},"quantity":2}
]}}`

func TestOrderShipmentEnsurer(t *testing.T) {
	template := json.RawMessage(`{"organization":{"meta":{}}}`)

	tests := []struct {
		name        string
		state       *client.MSOrderShipmentState
		stateErr    error
		templateErr error
		createErr   error

		wantErr           bool
		wantTemplateCalls int
		wantCreateCalls   int
		wantMessages      []string
	}{
		{
			name: "отгрузок нет — создаём отгрузку",
			state: &client.MSOrderShipmentState{
				HREF: "https://api.moysklad.ru/entity/customerorder/1",
				Name: "05754",
				Sum:  1772195.0,
			},
			wantTemplateCalls: 1,
			wantCreateCalls:   1,
		},
		{
			name: "отгрузок нет и шаблон упал — нотификация",
			state: &client.MSOrderShipmentState{
				Name: "05754",
				Sum:  1772195.0,
			},
			templateErr:       errors.New("timeout"),
			wantErr:           true,
			wantTemplateCalls: 1,
			wantMessages:      []string{"Не удалось создать отгрузку в заказ: 05754"},
		},
		{
			name: "отгрузок нет и создание упало — нотификация",
			state: &client.MSOrderShipmentState{
				Name: "05754",
				Sum:  1772195.0,
			},
			createErr:         errors.New("API returned 400"),
			wantErr:           true,
			wantTemplateCalls: 1,
			wantCreateCalls:   1,
			wantMessages:      []string{"Не удалось создать отгрузку в заказ: 05754"},
		},
		{
			name: "создание упало с ошибкой МС — текст ошибки в нотификации",
			state: &client.MSOrderShipmentState{
				Name: "05754",
				Sum:  1772195.0,
			},
			createErr: &client.MSAPIError{
				Status: "400 Bad Request",
				Errors: []string{"Недостаточно прав для выполнения операции"},
			},
			wantErr:           true,
			wantTemplateCalls: 1,
			wantCreateCalls:   1,
			wantMessages:      []string{"Не удалось создать отгрузку в заказ: 05754. Ошибка: Недостаточно прав для выполнения операции"},
		},
		{
			name: "отгрузка есть и сумма совпадает — без действий",
			state: &client.MSOrderShipmentState{
				Name:       "05754",
				Sum:        1772195.0,
				ShippedSum: 1772195.0,
				Demands:    []client.MSDemandMeta{{Meta: client.MSMeta{HREF: "https://api.moysklad.ru/entity/demand/1"}}},
			},
		},
		{
			name: "отгрузка есть и сумма не совпадает — нотификация на правку",
			state: &client.MSOrderShipmentState{
				Name:       "05754",
				Sum:        1772195.0,
				ShippedSum: 1700000.0,
				Demands:    []client.MSDemandMeta{{Meta: client.MSMeta{HREF: "https://api.moysklad.ru/entity/demand/1"}}},
			},
			wantMessages: []string{"В заказе 05754 нужно поправить отгрузку"},
		},
		{
			name:     "получение состояния упало — ошибка без нотификации",
			stateErr: errors.New("network"),
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msc := &stubShipmentClient{
				state:       tt.state,
				stateErr:    tt.stateErr,
				template:    template,
				templateErr: tt.templateErr,
				createErr:   tt.createErr,
			}
			notifier := &stubWarehouseNotifier{}

			uc := NewOrderShipmentEnsurer(msc, notifier, &stubCZ2Marking{}, newStubNotices())

			err := uc.EnsureOrderShipment(context.Background(), "order-1", "05754", "751234")
			if (err != nil) != tt.wantErr {
				t.Fatalf("EnsureOrderShipment error = %v, wantErr %v", err, tt.wantErr)
			}

			if msc.templateCalls != tt.wantTemplateCalls {
				t.Errorf("FetchDemandNewTemplate calls = %d, want %d", msc.templateCalls, tt.wantTemplateCalls)
			}

			if msc.createCalls != tt.wantCreateCalls {
				t.Errorf("CreateDemand calls = %d, want %d", msc.createCalls, tt.wantCreateCalls)
			}

			if len(notifier.messages) != len(tt.wantMessages) {
				t.Fatalf("notifications = %v, want %v", notifier.messages, tt.wantMessages)
			}

			for i, want := range tt.wantMessages {
				if notifier.messages[i] != want {
					t.Errorf("notification[%d] = %q, want %q", i, notifier.messages[i], want)
				}
			}

			if tt.wantCreateCalls > 0 && string(msc.lastCreatePayload) != string(template) {
				t.Errorf("CreateDemand payload = %s, want template as-is", msc.lastCreatePayload)
			}
		})
	}
}

// Маркированный заказ без кодов: отгрузка не создаётся, в чат — ошибка с
// кнопкой «Отгрузить повторно»; повторный экспорт сообщение не дублирует.
func TestEnsureOrderShipmentMissingCodes(t *testing.T) {
	oc := markedOrder()
	oc.Codes = oc.Codes[:1] // икра есть, соусу не хватает кодов
	oc.Missing = []cz2.MissingPosition{{ProductID: "p-sous", Name: "Соус", Need: 2, Have: 0}}

	msc := &stubShipmentClient{
		state:    &client.MSOrderShipmentState{Name: "19191", Sum: 100},
		template: json.RawMessage(markedTemplate),
	}
	notifier := &stubWarehouseNotifier{}
	notices := newStubNotices()
	uc := NewOrderShipmentEnsurer(msc, notifier, &stubCZ2Marking{state: oc}, notices)

	if err := uc.EnsureOrderShipment(context.Background(), "order-1", "19191", "751234"); err != nil {
		t.Fatalf("EnsureOrderShipment: %v", err)
	}

	if msc.createCalls != 0 {
		t.Fatalf("CreateDemand calls = %d, want 0 (кодов нет — отгрузку не создаём)", msc.createCalls)
	}
	if len(notifier.sent) != 1 {
		t.Fatalf("сообщений %d, want 1: %v", len(notifier.sent), notifier.sent)
	}
	wantText := "В заказе 19191 (РефГо: 751234 - нет кодов честного знака)"
	if notifier.sent[0] != wantText {
		t.Errorf("текст = %q, want %q", notifier.sent[0], wantText)
	}
	if len(notifier.buttons) != 1 || len(notifier.buttons[0]) != 1 {
		t.Fatalf("кнопки = %+v, want одна кнопка «Отгрузить повторно»", notifier.buttons)
	}
	if b := notifier.buttons[0][0]; b.Text != "Отгрузить повторно" || b.CallbackData != RetryCallbackPrefix+"order-1" {
		t.Errorf("кнопка = %+v", b)
	}
	if n, ok := notices.items["order-1"]; !ok || n.MessageID == 0 || n.RefgoNumber != "751234" {
		t.Errorf("уведомление не сохранено: %+v", notices.items)
	}

	// Повторный экспорт — сообщение уже висит, дубля нет.
	if err := uc.EnsureOrderShipment(context.Background(), "order-1", "19191", "751234"); err != nil {
		t.Fatalf("повторный EnsureOrderShipment: %v", err)
	}
	if len(notifier.sent) != 1 {
		t.Errorf("после повтора сообщений %d, want 1", len(notifier.sent))
	}
}

// Коды есть: отгрузка создаётся с кодами в позициях, выводы — по группам,
// комментарий и сообщение «прикрепить вывод» с кнопками.
func TestEnsureOrderShipmentMarkedSuccess(t *testing.T) {
	msc := &stubShipmentClient{
		state:    &client.MSOrderShipmentState{Name: "19191", Sum: 100},
		template: json.RawMessage(markedTemplate),
		// Позиции только что созданной отгрузки: из них берём НДС для вывода.
		demandPositions: []client.MSDemandPosition{
			demandPos("pos-1", "p-ikra", 1, 50000, 10, true),
			demandPos("pos-2", "p-sous", 2, 12000, 22, true),
		},
	}
	notifier := &stubWarehouseNotifier{}
	uc := NewOrderShipmentEnsurer(msc, notifier, &stubCZ2Marking{state: markedOrder()}, newStubNotices())
	uc.now = func() time.Time { return time.Date(2026, time.December, 17, 10, 0, 0, 0, time.UTC) }

	if err := uc.EnsureOrderShipment(context.Background(), "order-1", "19191", "751234"); err != nil {
		t.Fatalf("EnsureOrderShipment: %v", err)
	}

	assertTemplateTrackingCodes(t, msc.lastCreatePayload)
	assertRetireGroups(t, msc)
	assertCommentAndAttachMessage(t, msc, notifier)
}

// assertTemplateTrackingCodes — коды маркировки вставлены в строки шаблона
// по товарам: икра — 1 код, соус — 2.
func assertTemplateTrackingCodes(t *testing.T, payload json.RawMessage) {
	t.Helper()

	var doc struct {
		Positions struct {
			Rows []struct {
				TrackingCodes []struct {
					CIS string `json:"cis"`
				} `json:"trackingCodes"`
			} `json:"rows"`
		} `json:"positions"`
	}
	if err := json.Unmarshal(payload, &doc); err != nil {
		t.Fatalf("разбор шаблона: %v", err)
	}
	if len(doc.Positions.Rows) != 2 {
		t.Fatalf("строк в шаблоне %d, want 2", len(doc.Positions.Rows))
	}
	if got := doc.Positions.Rows[0].TrackingCodes; len(got) != 1 || got[0].CIS != "0104620018540563215KiSsk" {
		t.Errorf("коды икры = %+v", got)
	}
	if got := doc.Positions.Rows[1].TrackingCodes; len(got) != 2 {
		t.Errorf("кодов соуса %d, want 2", len(got))
	}
}

// assertRetireGroups — выводы из оборота по группам в порядке позиций заказа.
func assertRetireGroups(t *testing.T, msc *stubShipmentClient) {
	t.Helper()

	want := []string{"SEAFOOD", "GROCERY"}
	if len(msc.retireGroups) != len(want) || msc.retireGroups[0] != want[0] || msc.retireGroups[1] != want[1] {
		t.Fatalf("группы выводов = %v, want %v", msc.retireGroups, want)
	}
	if got := msc.retirePositions["SEAFOOD"]; len(got) != 1 || got[0].Quantity != 1 || len(got[0].Codes) != 1 || got[0].Price != 50000 || got[0].Vat != 10 || !got[0].VatEnabled {
		t.Errorf("позиции SEAFOOD = %+v, want цена 50000 и НДС 10", got)
	}
	if got := msc.retirePositions["GROCERY"]; len(got) != 1 || got[0].Quantity != 2 || len(got[0].Codes) != 2 || got[0].Price != 12000 || got[0].Vat != 22 || !got[0].VatEnabled {
		t.Errorf("позиции GROCERY = %+v, want цена 12000 и НДС 22", got)
	}
}

// assertCommentAndAttachMessage — комментарий отгрузки и сообщение складу с
// кнопками «Открыть отгрузку в МС» и «Прикрепил».
func assertCommentAndAttachMessage(t *testing.T, msc *stubShipmentClient, notifier *stubWarehouseNotifier) {
	t.Helper()

	wantComment := "Вывод из ассортимента 00071 от 17.12.2026\nВывод из ассортимента 00072 от 17.12.2026"
	if len(msc.descriptions) != 1 || msc.descriptions[0] != wantComment {
		t.Fatalf("комментарий = %v, want %q", msc.descriptions, wantComment)
	}
	if len(notifier.sent) != 1 || notifier.sent[0] != "Прикрепить вывод из ассортимента к отгрузке 19191" {
		t.Fatalf("сообщения = %v", notifier.sent)
	}
	if len(notifier.buttons) != 1 || len(notifier.buttons[0]) != 2 {
		t.Fatalf("кнопки = %+v, want URL + «Прикрепил»", notifier.buttons)
	}
	if b := notifier.buttons[0][0]; b.URL != demandViewURL+"demand-1" {
		t.Errorf("URL-кнопка = %+v", b)
	}
	if b := notifier.buttons[0][1]; b.Text != "Прикрепил" || b.CallbackData != AttachCallbackPrefix+"order-1" {
		t.Errorf("кнопка «Прикрепил» = %+v", b)
	}
}

// Отгрузка уже есть и коды в ней стоят — в чат «посмотреть вывод по отгрузке»,
// ничего не создаём.
func TestEnsureOrderShipmentExistingWithCodes(t *testing.T) {
	msc := &stubShipmentClient{
		state: &client.MSOrderShipmentState{
			Name:       "19191",
			Sum:        100,
			ShippedSum: 100,
			Demands:    []client.MSDemandMeta{{Meta: client.MSMeta{HREF: "https://api.moysklad.ru/api/remap/1.2/entity/demand/demand-7"}}},
		},
		demandPositions: []client.MSDemandPosition{{ID: "pos-1", Quantity: 1, TrackingCodes: []client.MSTrackingCode{{CIS: "01…"}}}},
	}
	notifier := &stubWarehouseNotifier{}
	uc := NewOrderShipmentEnsurer(msc, notifier, &stubCZ2Marking{state: markedOrder()}, newStubNotices())

	if err := uc.EnsureOrderShipment(context.Background(), "order-1", "19191", "751234"); err != nil {
		t.Fatalf("EnsureOrderShipment: %v", err)
	}

	if msc.createCalls != 0 || len(msc.retireGroups) != 0 || len(msc.positionCodes) != 0 {
		t.Errorf("ничего не создаём: create=%d retire=%v codes=%v", msc.createCalls, msc.retireGroups, msc.positionCodes)
	}
	if len(notifier.sent) != 1 || notifier.sent[0] != "Посмотреть вывод по отгрузке 19191" {
		t.Fatalf("сообщения = %v", notifier.sent)
	}
}

// Отгрузка уже есть, но без кодов — коды проставляем в позиции, затем выводы.
func TestEnsureOrderShipmentExistingWithoutCodes(t *testing.T) {
	msc := &stubShipmentClient{
		state: &client.MSOrderShipmentState{
			Name:       "19191",
			Sum:        100,
			ShippedSum: 100,
			Demands:    []client.MSDemandMeta{{Meta: client.MSMeta{HREF: "https://api.moysklad.ru/api/remap/1.2/entity/demand/demand-7"}}},
		},
		demandPositions: []client.MSDemandPosition{
			demandPos("pos-1", "p-ikra", 1, 50000, 10, true),
			demandPos("pos-2", "p-sous", 2, 0, 0, false),
		},
	}
	notifier := &stubWarehouseNotifier{}
	uc := NewOrderShipmentEnsurer(msc, notifier, &stubCZ2Marking{state: markedOrder()}, newStubNotices())
	uc.now = func() time.Time { return time.Date(2026, time.December, 17, 10, 0, 0, 0, time.UTC) }

	if err := uc.EnsureOrderShipment(context.Background(), "order-1", "19191", "751234"); err != nil {
		t.Fatalf("EnsureOrderShipment: %v", err)
	}

	if msc.createCalls != 0 {
		t.Errorf("CreateDemand calls = %d, want 0 (отгрузка уже есть)", msc.createCalls)
	}
	if len(msc.positionCodes) != 2 {
		t.Fatalf("коды в позиции = %v, want 2 вызова", msc.positionCodes)
	}
	if msc.positionCodes[0][0] != "demand-7" || msc.positionCodes[0][1] != "pos-1" || msc.positionCodes[0][2] != "0104620018540563215KiSsk" {
		t.Errorf("позиция 1 = %v", msc.positionCodes[0])
	}
	if len(msc.retireGroups) != 2 {
		t.Errorf("выводы = %v, want 2 группы", msc.retireGroups)
	}
	if len(msc.descriptions) != 1 {
		t.Errorf("комментарий = %v, want 1", msc.descriptions)
	}
}

// demandPos — позиция отгрузки: id, товар (uuid в href), количество, цена
// (копейки) и НДС (ставка + признак; false — «БЕЗ НДС»).
func demandPos(id, productID string, qty float64, price int64, vat int, vatEnabled bool) client.MSDemandPosition {
	p := client.MSDemandPosition{ID: id, Quantity: qty, Price: price, Vat: vat, VatEnabled: vatEnabled}
	p.Assortment.Meta.Href = "https://api.moysklad.ru/api/remap/1.2/entity/product/" + productID

	return p
}

// Кнопка «Отгрузить повторно»: коды досканировали — отгрузка создаётся,
// старое сообщение с ошибкой удаляется, уведомление снимается.
func TestHandleCZ2Retry(t *testing.T) {
	msc := &stubShipmentClient{
		state:    &client.MSOrderShipmentState{Name: "19191", Sum: 100},
		template: json.RawMessage(markedTemplate),
	}
	notifier := &stubWarehouseNotifier{}
	notices := newStubNotices()
	notices.items["order-1"] = cz2.ShipNotice{OrderID: "order-1", OrderName: "19191", RefgoNumber: "751234", ChatID: 100, MessageID: 55}
	uc := NewOrderShipmentEnsurer(msc, notifier, &stubCZ2Marking{state: markedOrder()}, notices)

	if err := uc.HandleCZ2Retry(context.Background(), "cb-1", 100, 55, "order-1"); err != nil {
		t.Fatalf("HandleCZ2Retry: %v", err)
	}

	if len(notifier.answered) != 1 || notifier.answered[0] != "cb-1" {
		t.Errorf("callback не подтверждён: %v", notifier.answered)
	}
	if msc.createCalls != 1 {
		t.Errorf("CreateDemand calls = %d, want 1", msc.createCalls)
	}
	if len(notifier.deleted) != 1 || notifier.deleted[0] != [2]int64{100, 55} {
		t.Errorf("удалённые сообщения = %v, want [{100 55}]", notifier.deleted)
	}
	if _, ok := notices.items["order-1"]; ok {
		t.Errorf("уведомление не снято: %+v", notices.items)
	}
}

// Кнопка «Прикрепил»: сообщение убирается, уведомление снимается.
func TestHandleCZ2Attached(t *testing.T) {
	notifier := &stubWarehouseNotifier{}
	notices := newStubNotices()
	uc := NewOrderShipmentEnsurer(&stubShipmentClient{}, notifier, &stubCZ2Marking{}, notices)

	if err := uc.HandleCZ2Attached(context.Background(), "cb-2", 100, 77, ""); err != nil {
		t.Fatalf("HandleCZ2Attached: %v", err)
	}
	if len(notifier.answered) != 1 || notifier.answered[0] != "cb-2" {
		t.Errorf("callback не подтверждён: %v", notifier.answered)
	}
	if len(notifier.deleted) != 1 || notifier.deleted[0] != [2]int64{100, 77} {
		t.Errorf("удалённые сообщения = %v", notifier.deleted)
	}
}
