package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"warehouseHelper/internal/cz2"
	"warehouseHelper/internal/cz2/marking"
	"warehouseHelper/internal/msclient/client"
)

// fakeClient — заказ МойСклада из горстки позиций; остальное не нужно.
type fakeClient struct {
	order     *client.MSOrder
	positions []client.MSPosition
	search    []client.MSOrder
	err       error
}

func (f *fakeClient) FetchOrderByID(_ context.Context, _ string) (*client.MSOrder, json.RawMessage, error) {
	if f.err != nil {
		return nil, nil, f.err
	}

	return f.order, nil, nil
}

func (f *fakeClient) FetchOrderPositionsByHREF(_ context.Context, _ *client.MSOrder) ([]client.MSPosition, []json.RawMessage, error) {
	if f.err != nil {
		return nil, nil, f.err
	}

	return f.positions, nil, nil
}

func (f *fakeClient) SearchCustomerOrdersByName(_ context.Context, _ string) ([]client.MSOrder, error) {
	if f.err != nil {
		return nil, f.err
	}

	return f.search, nil
}

// fakeRepo — коды в памяти: заказы в порядке заведения (как BIGSERIAL id в
// базе), ключ кодов — uuid заказа. Номер (name) — подпись: год от года он
// повторяется, поэтому «последний заведённый» ищется так же, как в базе, — по
// порядку заведения.
type fakeRepo struct {
	orders []cz2.SavedOrder      // в порядке заведения: последний — свежий
	codes  map[string][]cz2.Code // uuid → коды
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{codes: map[string][]cz2.Code{}}
}

// addOrder — заказ уже в базе (как после SaveCZ2Codes).
func (f *fakeRepo) addOrder(id, name string, created time.Time, codes ...cz2.Code) {
	f.orders = append(f.orders, cz2.SavedOrder{ID: id, Name: name, Created: created})
	f.codes[id] = append(f.codes[id], codes...)
}

func (f *fakeRepo) CZ2CodesByOrderUUID(_ context.Context, orderUUID string) ([]cz2.Code, error) {
	return f.codes[orderUUID], nil
}

func (f *fakeRepo) SaveCZ2Codes(_ context.Context, orderID, orderName string, codes []cz2.Code) (int, error) {
	if i := slices.IndexFunc(f.orders, func(o cz2.SavedOrder) bool { return o.ID == orderID }); i >= 0 {
		f.orders[i].Name = orderName
	} else {
		f.orders = append(f.orders, cz2.SavedOrder{ID: orderID, Name: orderName, Created: time.Now()})
	}
	have := map[string]bool{}
	for _, c := range f.codes[orderID] {
		have[c.Code] = true
	}
	added := 0
	for _, c := range codes {
		if have[c.Code] {
			continue
		}
		have[c.Code] = true
		f.codes[orderID] = append(f.codes[orderID], c)
		added++
	}

	return added, nil
}

// CZ2OrderCodesByName — заказ с этим номером, который заводён последним, его
// коды и сколько всего заказов в базе носят тот же номер.
func (f *fakeRepo) CZ2OrderCodesByName(_ context.Context, orderName string) (cz2.StoredOrder, error) {
	var (
		last  cz2.SavedOrder
		total int
	)
	for _, o := range f.orders {
		if o.Name != orderName {
			continue
		}
		total++
		last = o
	}
	if total == 0 {
		return cz2.StoredOrder{}, nil
	}

	return cz2.StoredOrder{Order: last, Codes: f.codes[last.ID], Total: total}, nil
}

func posHREF(id string) client.MSMeta {
	return client.MSMeta{HREF: "https://api.moysklad.ru/api/remap/1.2/entity/product/" + id}
}

func TestMarkedOrder(t *testing.T) {
	const orderID = "09a4d492-f9f2-11f1-0a80-1ce5000ad28a"
	fc := &fakeClient{
		order: &client.MSOrder{ID: orderID, Name: "19191"},
		positions: []client.MSPosition{
			{Quantity: 1, Assortment: client.MSAssortment{Meta: posHREF("p-ikra"), Name: "Икра кеты", TrackingType: "SEAFOOD"}},
			{Quantity: 5, Assortment: client.MSAssortment{Meta: posHREF("p-bread"), Name: "Хлеб", TrackingType: "NOT_TRACKED"}},
			{Quantity: 2, Assortment: client.MSAssortment{Meta: posHREF("p-sous"), Name: "Соус", TrackingType: "GROCERY"}},
			{Quantity: 0, Assortment: client.MSAssortment{Meta: posHREF("p-zero"), Name: "Ноль", TrackingType: "GROCERY"}},
		},
	}
	uc := NewUseCase(fc, newFakeRepo())

	order, err := uc.MarkedOrder(context.Background(), "https://mskld.ru/ent/customerorder/"+orderID)
	if err != nil {
		t.Fatalf("MarkedOrder: %v", err)
	}
	if order.ID != orderID || order.Name != "19191" {
		t.Fatalf("шапка: %+v", order)
	}
	if len(order.Positions) != 2 {
		t.Fatalf("маркированных позиций %d, ждали 2: %+v", len(order.Positions), order.Positions)
	}
	if p := order.Positions[0]; p.ProductID != "p-ikra" || p.Name != "Икра кеты" || p.Qty != 1 || p.TrackingType != "SEAFOOD" {
		t.Fatalf("позиция 0: %+v", p)
	}
	if p := order.Positions[1]; p.ProductID != "p-sous" || p.Qty != 2 || p.TrackingType != "GROCERY" {
		t.Fatalf("позиция 1: %+v", p)
	}
}

// MarkedOrderState — сверка кодов заказа: чего не хватает до комплекта.
func TestMarkedOrderState(t *testing.T) {
	const orderID = "09a4d492-f9f2-11f1-0a80-1ce5000ad28a"
	fc := &fakeClient{
		order: &client.MSOrder{ID: orderID, Name: "19191"},
		positions: []client.MSPosition{
			{Quantity: 1, Assortment: client.MSAssortment{Meta: posHREF("p-ikra"), Name: "Икра кеты", TrackingType: "SEAFOOD"}},
			{Quantity: 2, Assortment: client.MSAssortment{Meta: posHREF("p-sous"), Name: "Соус", TrackingType: "GROCERY"}},
		},
	}
	repo := newFakeRepo()
	repo.addOrder(orderID, "19191", time.Date(2026, time.December, 10, 0, 0, 0, 0, time.UTC),
		cz2.Code{ProductID: "p-ikra", Code: "0104620018540563215KiSsk91EE1292sUFg="},
		cz2.Code{ProductID: "p-sous", Code: "0100810020931822215U6gY2?N-mQUA93CMa0"},
	)
	uc := NewUseCase(fc, repo)

	state, err := uc.MarkedOrderState(context.Background(), orderID)
	if err != nil {
		t.Fatalf("MarkedOrderState: %v", err)
	}
	if len(state.Order.Positions) != 2 || state.Complete() {
		t.Fatalf("неполный комплект: Complete=%v, позиции=%+v", state.Complete(), state.Order.Positions)
	}
	if len(state.Missing) != 1 || state.Missing[0].ProductID != "p-sous" || state.Missing[0].Need != 2 || state.Missing[0].Have != 1 {
		t.Fatalf("Missing = %+v, want соус 2/1", state.Missing)
	}

	repo.codes[orderID] = append(repo.codes[orderID], cz2.Code{ProductID: "p-sous", Code: "0100810020931822215TkkYiNbInt=o93XXSs"})
	state, err = uc.MarkedOrderState(context.Background(), orderID)
	if err != nil {
		t.Fatalf("MarkedOrderState (полный): %v", err)
	}
	if !state.Complete() || len(state.Missing) != 0 {
		t.Fatalf("Complete=%v Missing=%+v, want полный комплект", state.Complete(), state.Missing)
	}
}

// Заказ без маркированных товаров: позиций нет, Complete истинно — отгрузка
// идёт обычным путём.
func TestMarkedOrderStateNoMarked(t *testing.T) {
	const orderID = "11111111-2222-3333-4444-555555555555"
	fc := &fakeClient{
		order: &client.MSOrder{ID: orderID, Name: "05754"},
		positions: []client.MSPosition{
			{Quantity: 5, Assortment: client.MSAssortment{Meta: posHREF("p-bread"), Name: "Хлеб", TrackingType: "NOT_TRACKED"}},
		},
	}
	uc := NewUseCase(fc, newFakeRepo())

	state, err := uc.MarkedOrderState(context.Background(), orderID)
	if err != nil {
		t.Fatalf("MarkedOrderState: %v", err)
	}
	if len(state.Order.Positions) != 0 || !state.Complete() {
		t.Fatalf("позиции=%+v Complete=%v, want пусто/true", state.Order.Positions, state.Complete())
	}
}

func TestMarkedOrderBadLink(t *testing.T) {
	uc := NewUseCase(&fakeClient{err: errors.New("не должны звать МС")}, newFakeRepo())
	_, err := uc.MarkedOrder(context.Background(), "https://example.com/nothing")
	if !errors.Is(err, cz2.ErrBadOrderLink) {
		t.Fatalf("err = %v, ждали ErrBadOrderLink", err)
	}
}

func TestMarkedOrderClientError(t *testing.T) {
	uc := NewUseCase(&fakeClient{err: errors.New("МС недоступен")}, newFakeRepo())
	_, err := uc.MarkedOrder(context.Background(), "09a4d492-f9f2-11f1-0a80-1ce5000ad28a")
	if err == nil {
		t.Fatal("ждали ошибку клиента")
	}
}

func TestFindOrdersByName(t *testing.T) {
	// Три заказа с одним номером (номер повторяется год от года) — отдаём
	// списком оператору, свежие сверху; неточные имена отсеиваются.
	fc := &fakeClient{search: []client.MSOrder{
		{ID: "old-2021", Name: "19191", Moment: "2021-11-05 10:09:00.000", Sum: 113543500},
		{ID: "new-2026", Name: "19191", Moment: "2026-12-05 23:10:00.000", Sum: 64020000},
		{ID: "mid-2023", Name: "19191", Moment: "2023-12-27 19:56:00.000", Sum: 118153500},
		{ID: "other", Name: "191910", Moment: "2026-12-06 00:00:00.000"},
	}}
	uc := NewUseCase(fc, newFakeRepo())

	cands, err := uc.FindOrdersByName(context.Background(), " 19191 ")
	if err != nil {
		t.Fatalf("FindOrdersByName: %v", err)
	}
	if len(cands) != 3 {
		t.Fatalf("кандидатов %d, ждали 3 (неточное имя отсеивается): %+v", len(cands), cands)
	}
	want := []string{"new-2026", "mid-2023", "old-2021"}
	for i, id := range want {
		if cands[i].ID != id {
			t.Errorf("кандидат %d: %s, ждали %s (свежие сверху)", i, cands[i].ID, id)
		}
	}
}

func TestFindOrdersByNameEmpty(t *testing.T) {
	fc := &fakeClient{search: []client.MSOrder{
		{ID: "other", Name: "19190", Moment: "2026-12-05 23:10:00.000"},
	}}
	uc := NewUseCase(fc, newFakeRepo())
	cands, err := uc.FindOrdersByName(context.Background(), "19191")
	if err != nil {
		t.Fatalf("err = %v, ждали пустой список без ошибки", err)
	}
	if len(cands) != 0 {
		t.Fatalf("кандидатов %d, ждали 0", len(cands))
	}
}

func TestMarkedOrderNumberIsNotLink(t *testing.T) {
	uc := NewUseCase(&fakeClient{}, newFakeRepo())
	_, err := uc.MarkedOrder(context.Background(), "19191")
	if !errors.Is(err, cz2.ErrBadOrderLink) {
		t.Fatalf("err = %v, ждали ErrBadOrderLink (MarkedOrder — только по uuid)", err)
	}
}

func TestSaveCodes(t *testing.T) {
	repo := newFakeRepo()
	uc := NewUseCase(&fakeClient{}, repo)
	const (
		orderID  = "09a4d492-f9f2-11f1-0a80-1ce5000ad28a"
		orderNum = " 19191 "
	)
	// Первый код пришёл с AIM-префиксом, его же дубль — в русской раскладке
	// (после чистки строки совпадают — в базу идёт один), третий код — другой
	// товар, четвёртый пустой (пропускается).
	const want2 = "0100810020931860215TkkYiNbInt=o93XXSs"
	codes := []cz2.Code{
		{ProductID: "p1", ProductName: "Икра", Code: "]d20100810020931860215U6gY2?N-mQUA93CMa0"},
		{ProductID: "p2", ProductName: "Соус", Code: want2},
		{ProductID: "p1", ProductName: "Икра", Code: "0100810020931860215Г6пН2,Т-ьЙГФ93СЬф0"},
		{ProductID: "p2", ProductName: "Соус", Code: "   "},
	}
	saved, err := uc.SaveCodes(context.Background(), orderID, orderNum, codes)
	if err != nil {
		t.Fatalf("SaveCodes: %v", err)
	}
	if saved != 2 {
		t.Fatalf("сохранено %d, ждали 2", saved)
	}
	if len(repo.orders) != 1 || repo.orders[0].ID != orderID || repo.orders[0].Name != "19191" {
		t.Fatalf("заказ в базе: %+v, ждали uuid=%s номер=19191", repo.orders, orderID)
	}
	want := "0100810020931860215U6gY2?N-mQUA93CMa0"
	if got := repo.codes[orderID][0].Code; got != want {
		t.Fatalf("код 0: %q, ждали %q", got, want)
	}
	if got := repo.codes[orderID][1].Code; got != want2 {
		t.Fatalf("код 1: %q, ждали %q", got, want2)
	}
	// Повторный скан — не дубль и не ошибка.
	saved, err = uc.SaveCodes(context.Background(), orderID, orderNum, codes[:1])
	if err != nil || saved != 0 {
		t.Fatalf("повтор: saved=%d err=%v, ждали 0/nil", saved, err)
	}
	if len(repo.codes[orderID]) != 2 {
		t.Fatalf("дубли в базе: %+v", repo.codes[orderID])
	}
}

func TestSaveCodesBadCode(t *testing.T) {
	uc := NewUseCase(&fakeClient{}, newFakeRepo())
	_, err := uc.SaveCodes(context.Background(), "09a4d492-f9f2-11f1-0a80-1ce5000ad28a", "19191", []cz2.Code{
		{ProductID: "p1", ProductName: "Икра", Code: "ABC123"},
	})
	if !errors.Is(err, cz2.ErrBadCode) {
		t.Fatalf("err = %v, ждали ErrBadCode", err)
	}
}

func TestSaveCodesEmpty(t *testing.T) {
	uc := NewUseCase(&fakeClient{}, newFakeRepo())
	_, err := uc.SaveCodes(context.Background(), "09a4d492-f9f2-11f1-0a80-1ce5000ad28a", "19191", []cz2.Code{{Code: ""}})
	if !errors.Is(err, cz2.ErrNoCodes) {
		t.Fatalf("err = %v, ждали ErrNoCodes", err)
	}
	_, err = uc.SaveCodes(context.Background(), "09a4d492-f9f2-11f1-0a80-1ce5000ad28a", "  ", []cz2.Code{{Code: "0100810020931860215U6gY2?N-mQUA93CMa0"}})
	if !errors.Is(err, cz2.ErrEmptyOrderName) {
		t.Fatalf("err = %v, ждали ErrEmptyOrderName", err)
	}
}

func TestOrderCodes(t *testing.T) {
	repo := newFakeRepo()
	repo.addOrder("uuid-1", "19191", time.Date(2026, time.December, 10, 0, 0, 0, 0, time.UTC),
		cz2.Code{ProductID: "p1", ProductName: "Икра", Code: "0100810020931860215U6gY2?N-mQUA93CMa0"},
	)
	uc := NewUseCase(&fakeClient{}, repo)

	view, err := uc.OrderCodes(context.Background(), " 19191 ")
	if err != nil || view.Order.Name != "19191" || view.Order.ID != "uuid-1" || len(view.Codes) != 1 {
		t.Fatalf("OrderCodes: %+v err=%v", view, err)
	}
	if view.Others != 0 {
		t.Fatalf("Others = %d, ждали 0 (номер в базе один)", view.Others)
	}
	if _, err := uc.OrderCodes(context.Background(), ""); !errors.Is(err, cz2.ErrEmptyOrderName) {
		t.Fatalf("пустой номер: err = %v", err)
	}
	if _, err := uc.OrderCodes(context.Background(), "99999"); !errors.Is(err, cz2.ErrOrderNotFound) {
		t.Fatalf("неизвестный номер: err = %v", err)
	}
}

// Номер заказа год от года повторяется: заказ 2026 года «1» и заказ 2027 года
// «1» — разные заказы с разными кодами. Коды не смешиваются (ключ — uuid),
// «Просмотреть» по номеру открывает последний заведённый и говорит, что номер
// в базе не один.
func TestOrderCodesSameNameDifferentOrders(t *testing.T) {
	const (
		uuid2026 = "aaaa1111-0000-0000-0000-000000000001"
		uuid2027 = "bbbb2222-0000-0000-0000-000000000001"
		code2026 = "0100810020931860215U6gY2?N-mQUA93CMa0"
		code2027 = "0100810020931860215TkkYiNbInt=o93XXSs"
	)
	repo := newFakeRepo()
	repo.addOrder(uuid2026, "1", time.Date(2026, time.December, 20, 0, 0, 0, 0, time.UTC),
		cz2.Code{ProductID: "p1", ProductName: "Икра", Code: code2026})
	uc := NewUseCase(&fakeClient{}, repo)

	if _, err := uc.SaveCodes(context.Background(), uuid2027, "1", []cz2.Code{
		{ProductID: "p1", ProductName: "Икра", Code: code2027},
	}); err != nil {
		t.Fatalf("SaveCodes 2027: %v", err)
	}

	// Коды прошлогоднего заказа на месте и не пополнились кодами нового.
	if got := repo.codes[uuid2026]; len(got) != 1 || got[0].Code != code2026 {
		t.Fatalf("коды заказа 2026: %+v, ждали только %q", got, code2026)
	}
	if got := repo.codes[uuid2027]; len(got) != 1 || got[0].Code != code2027 {
		t.Fatalf("коды заказа 2027: %+v, ждали только %q", got, code2027)
	}

	view, err := uc.OrderCodes(context.Background(), "1")
	if err != nil {
		t.Fatalf("OrderCodes: %v", err)
	}
	if view.Order.ID != uuid2027 {
		t.Fatalf("открыт заказ %s, ждали последний заведённый %s", view.Order.ID, uuid2027)
	}
	if len(view.Codes) != 1 || view.Codes[0].Code != code2027 {
		t.Fatalf("коды открытого заказа: %+v, ждали только %q", view.Codes, code2027)
	}
	if view.Others != 1 {
		t.Fatalf("Others = %d, ждали 1 (в базе ещё заказ 2026 с тем же номером)", view.Others)
	}
}

// Код из стенда после нормализации снова собирается в символ (страховка от
// расхождения «сохранили одно — печатаем другое»).
func TestSavedCodeEncodes(t *testing.T) {
	if _, err := marking.EncodePNG("0100810020931860215U6gY2?N-mQUA93CMa0"); err != nil {
		t.Fatalf("EncodePNG: %v", err)
	}
}

// Код с недопустимыми символами (касса их отвергает) не сохраняем.
func TestSaveCodesBadChars(t *testing.T) {
	uc := NewUseCase(&fakeClient{}, newFakeRepo())
	_, err := uc.SaveCodes(context.Background(), "09a4d492-f9f2-11f1-0a80-1ce5000ad28a", "19191", []cz2.Code{
		{ProductID: "p1", ProductName: "Соус", Code: "0100810020931822215Di4m@R^h'gpH93JKTS"},
	})
	if !errors.Is(err, cz2.ErrBadCode) {
		t.Fatalf("err = %v, ждали ErrBadCode", err)
	}
}
