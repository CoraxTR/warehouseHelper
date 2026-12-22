package usecase

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"warehouseHelper/internal/stock"
)

// mockRepo — хранилище-заглушка: возвращает фикс. лоты, запоминает вызовы.
type mockRepo struct {
	products    []stock.Product
	updates     []updateCall
	err         error                    // ошибка LoadAllStock (WarmUp)
	updateErr   error                    // ошибка SetManualDiscount
	writeErr    error                    // ошибка ReplaceStockLots
	catalog     map[string]stock.Product // каталог для LoadProductsByCodes
	writes      []stock.ProductWrite     // записанные замены
	productByID map[string]stock.Product // для LoadProductByID
	groupNames  map[string]string        // для LoadGroupNameByCode
	accepted    []stock.LotIn            // принятые партии (AcceptStockLots)
	acceptErr   error                    // ошибка AcceptStockLots
	picked      []stock.PickLotIn        // списанные единицы (PickStockLots)
	pickErr     error                    // ошибка PickStockLots

	discounts      []stock.DiscountWrite // записанные «просто»-скидки (SetDiscounts)
	discountErr    error                 // ошибка SetDiscounts
	onSetDiscounts func()                // хук теста: проверка порядка «БД → кэш → событие»

	replaceCalls     int // число вызовов ReplaceStockLots (+1 на вызов, даже если writes пуст)
	loadByCodesCalls int // число вызовов LoadProductsByCodes
}

type updateCall struct {
	productID      string
	bestBefore     time.Time
	generalManual  *int16
	telegramManual *int16
}

func (m *mockRepo) LoadAllStock(context.Context) ([]stock.Product, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.products, nil
}

func (m *mockRepo) SetManualDiscount(_ context.Context, productID string, bestBefore time.Time, generalManual, telegramManual *int16) error {
	if m.updateErr != nil {
		return m.updateErr
	}
	m.updates = append(m.updates, updateCall{productID, bestBefore, generalManual, telegramManual})
	return nil
}

func (m *mockRepo) LoadProductsByCodes(_ context.Context, codes []string) (map[string]stock.Product, error) {
	m.loadByCodesCalls++
	out := make(map[string]stock.Product, len(codes))
	for _, c := range codes {
		if p, ok := m.catalog[c]; ok {
			out[c] = p
		}
	}
	return out, nil
}

func (m *mockRepo) LoadProductByID(_ context.Context, productID string) (stock.Product, error) {
	p, ok := m.productByID[productID]
	if !ok {
		return stock.Product{}, stock.ErrProductNotFound
	}
	return p, nil
}

func (m *mockRepo) LoadGroupNameByCode(_ context.Context, groupCode string) (string, error) {
	return m.groupNames[groupCode], nil
}

func (m *mockRepo) ReplaceStockLots(_ context.Context, writes []stock.ProductWrite) error {
	m.replaceCalls++
	if m.writeErr != nil {
		return m.writeErr
	}
	m.writes = append(m.writes, writes...)
	return nil
}

func (m *mockRepo) AcceptStockLots(_ context.Context, lots []stock.LotIn) error {
	if m.acceptErr != nil {
		return m.acceptErr
	}
	m.accepted = append(m.accepted, lots...)
	return nil
}

func (m *mockRepo) PickStockLots(_ context.Context, lots []stock.PickLotIn) error {
	if m.pickErr != nil {
		return m.pickErr
	}
	m.picked = append(m.picked, lots...)
	return nil
}

// SetDiscounts — заглушка шва записи «просто»-скидок: копит батч, умеет отдавать
// ошибку и звать хук (тест ловит момент вызова: кэш в нём ещё не обновлён).
func (m *mockRepo) SetDiscounts(_ context.Context, writes []stock.DiscountWrite) error {
	if m.discountErr != nil {
		return m.discountErr
	}
	m.discounts = append(m.discounts, writes...)
	if m.onSetDiscounts != nil {
		m.onSetDiscounts()
	}
	return nil
}

// mockPub — публикатор-заглушка, копит события и снапшоты каталога.
// ВНИМАНИЕ: в SetDiscounts публикация идёт под mu.Lock — хук не должен
// обращаться к кэшу юзкейса (Snapshot возьмёт RLock → самодедлок).
type mockPub struct {
	events    []stock.Event
	snapshots [][]stock.Product
}

func (m *mockPub) PublishStockChange(e stock.Event) {
	m.events = append(m.events, e)
}

func (m *mockPub) PublishCatalogSnapshot(rows []stock.Product) {
	m.snapshots = append(m.snapshots, rows)
}

// mockNotifier — уведомитель склада-заглушка (дефициты списания).
type mockNotifier struct {
	texts []string
	err   error
}

func (m *mockNotifier) NotifyWarehouse(text string) error {
	if m.err != nil {
		return m.err
	}
	m.texts = append(m.texts, text)
	return nil
}

func d(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

// testStock — два товара в двух группах, лоты по возрастанию сроков.
func testStock() []stock.Product {
	produced := d(2026, 8, 28)
	return []stock.Product{
		{
			ID: "p1", InternalCode: "10100001", Name: "Хлеб бородинский", GroupName: "Хлебобулочные", ShortList: true,
			Lots: []stock.Lot{
				{BestBefore: d(2026, 9, 1), Qty: 2, General: new(int16(5))},
				{BestBefore: d(2026, 9, 5), Qty: 5, Telegram: new(int16(20))},
				{BestBefore: d(2026, 9, 10), Qty: 10, ProducedOn: &produced},
			},
		},
		{
			ID: "p2", InternalCode: "20100002", Name: "Молоко", GroupName: "Молочные", ShortList: false,
			Lots: []stock.Lot{
				{BestBefore: d(2026, 9, 3), Qty: 7},
			},
		},
	}
}

func newTestUC(repo Repository, pub Publisher) *StockUseCase {
	return NewStockUseCase(repo, pub, nil, nil)
}

func TestWarmUp(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	uc := newTestUC(repo, nil)

	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	// byCode построен — шов будущей приёмки.
	if id, ok := uc.byCode["10100001"]; !ok || id != "p1" {
		t.Errorf("byCode[10100001] = %q, %v; want p1, true", id, ok)
	}

	snap := uc.Snapshot()
	if len(snap) != 2 {
		t.Fatalf("Snapshot: len = %d, want 2", len(snap))
	}
	if snap[0].GroupName != "Молочные" || snap[1].GroupName != "Хлебобулочные" {
		t.Errorf("Snapshot порядок групп: %q, %q; want Молочные, Хлебобулочные", snap[0].GroupName, snap[1].GroupName)
	}
	if len(snap[1].Lots) != 3 {
		t.Fatalf("Лоты p1: len = %d, want 3", len(snap[1].Lots))
	}
	if !snap[1].Lots[0].BestBefore.Equal(d(2026, 9, 1)) || !snap[1].Lots[2].BestBefore.Equal(d(2026, 9, 10)) {
		t.Errorf("Лоты p1 не по возрастанию best_before: %v", snap[1].Lots)
	}
}

func TestWarmUpRepoError(t *testing.T) {
	repo := &mockRepo{err: errors.New("pg down")}
	uc := newTestUC(repo, nil)

	if err := uc.WarmUp(context.Background()); err == nil {
		t.Fatal("WarmUp: want error, got nil")
	}
}

func TestWarmUpEmpty(t *testing.T) {
	uc := newTestUC(&mockRepo{}, nil)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}
	if snap := uc.Snapshot(); len(snap) != 0 {
		t.Fatalf("Snapshot пустого кэша: len = %d, want 0", len(snap))
	}
}

// TestReloadCatalog — шов goods «каталог изменился»: после перечитывания
// новый товар каталога (появился в БД уже после старта) попадает в снапшот,
// и клиентам рассылается свежий снапшот.
func TestReloadCatalog(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	pub := &mockPub{}
	uc := newTestUC(repo, pub)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}
	if snap := uc.Snapshot(); len(snap) != 2 {
		t.Fatalf("WarmUp: len = %d, want 2", len(snap))
	}

	// Товар добавлен в products после старта приложения (выгрузка из МС).
	repo.products = append(testStock(), stock.Product{
		ID: "p3", InternalCode: "30100003", Name: "Сыр", GroupName: "Молочные", ShortList: true,
	})
	if err := uc.ReloadCatalog(context.Background()); err != nil {
		t.Fatalf("ReloadCatalog: %v", err)
	}

	snap := uc.Snapshot()
	if len(snap) != 3 {
		t.Fatalf("ReloadCatalog: len = %d, want 3 (весь каталог)", len(snap))
	}
	if id, ok := uc.byCode["30100003"]; !ok || id != "p3" {
		t.Errorf("byCode[30100003] = %q, %v; want p3, true", id, ok)
	}
	if len(pub.snapshots) != 1 || len(pub.snapshots[0]) != 3 {
		t.Errorf("PublishCatalogSnapshot: %d вызовов, want 1 с 3 строками", len(pub.snapshots))
	}
}

// TestReloadCatalogError — ошибка чтения каталога не трогает текущий кэш
// и не публикует снапшот (следующая выгрузка повторит перечитывание).
func TestReloadCatalogError(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	pub := &mockPub{}
	uc := newTestUC(repo, pub)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	repo.err = errors.New("pg down")
	if err := uc.ReloadCatalog(context.Background()); err == nil {
		t.Fatal("ReloadCatalog: want error, got nil")
	}
	if snap := uc.Snapshot(); len(snap) != 2 {
		t.Fatalf("кэш после ошибки: len = %d, want 2 (прежний)", len(snap))
	}
	if len(pub.snapshots) != 0 {
		t.Errorf("PublishCatalogSnapshot на ошибке: %d, want 0", len(pub.snapshots))
	}
}

// TestWarmUpKeepsProductsWithoutLots — LoadAllStock отдаёт ВЕСЬ каталог:
// товар без строк в product_stock приходит с пустым Lots и не теряется
// (страницы «Сроки» показывают ассортимент, клетки заполняются по мере
// прихода партий).
func TestWarmUpKeepsProductsWithoutLots(t *testing.T) {
	repo := &mockRepo{products: append(testStock(), stock.Product{
		ID: "p3", InternalCode: "30100003", Name: "Сыр без остатков",
		GroupName: "Молочные", ShortList: true,
	})}
	uc := newTestUC(repo, nil)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	snap := uc.Snapshot()
	if len(snap) != 3 {
		t.Fatalf("Snapshot: len = %d, want 3 (весь каталог)", len(snap))
	}
	// p3 — в «Молочные» после «Молоко» (товары группы по алфавиту имени).
	if snap[0].ID != "p2" || snap[1].ID != "p3" || snap[1].Name != "Сыр без остатков" {
		t.Errorf("Snapshot порядок: %q, %q; want p2 (Молоко), p3 (Сыр без остатков)", snap[0].Name, snap[1].Name)
	}
	if len(snap[1].Lots) != 0 {
		t.Errorf("Lots товара без остатков: %+v, want пустой", snap[1].Lots)
	}
	if !snap[1].ShortList {
		t.Error("short_list товара без остатков потерян")
	}
	// byCode строится по всему каталогу, не только по товарам с остатками.
	if id, ok := uc.byCode["30100003"]; !ok || id != "p3" {
		t.Errorf("byCode[30100003] = %q, %v; want p3, true", id, ok)
	}
}

func TestSetManualDiscount(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	pub := &mockPub{}
	uc := newTestUC(repo, pub)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	err := uc.SetManualDiscount(context.Background(), "p1", d(2026, 9, 1), new(int16(7)), new(int16(0)))
	if err != nil {
		t.Fatalf("SetManualDiscount: %v", err)
	}

	// Репо получил значения.
	if len(repo.updates) != 1 {
		t.Fatalf("repo.updates: len = %d, want 1", len(repo.updates))
	}
	up := repo.updates[0]
	if up.productID != "p1" || !up.bestBefore.Equal(d(2026, 9, 1)) {
		t.Errorf("UPDATE args: (%s, %s)", up.productID, up.bestBefore.Format(time.DateOnly))
	}
	if up.generalManual == nil || *up.generalManual != 7 {
		t.Errorf("generalManual = %v, want 7", up.generalManual)
	}
	if up.telegramManual == nil || *up.telegramManual != 0 {
		t.Errorf("telegramManual = %v, want 0 (заданный ноль)", up.telegramManual)
	}

	// Кэш обновлён.
	snap := uc.Snapshot()
	if got := snap[1].Lots[0].GeneralManual; got == nil || *got != 7 {
		t.Errorf("кэш general_manual = %v, want 7", got)
	}

	// Событие опубликовано.
	if len(pub.events) != 1 {
		t.Fatalf("событий: %d, want 1", len(pub.events))
	}
	e := pub.events[0]
	if e.Kind != stock.EventLotUpsert || e.ProductID != "p1" {
		t.Errorf("событие: kind=%q product=%q", e.Kind, e.ProductID)
	}
	if e.Lot == nil || e.Lot.GeneralManual == nil || *e.Lot.GeneralManual != 7 {
		t.Errorf("событие не несёт обновлённый лот: %+v", e.Lot)
	}
}

func TestSetManualDiscountReset(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	uc := newTestUC(repo, nil)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	// nil = сброс (NULL в БД).
	if err := uc.SetManualDiscount(context.Background(), "p1", d(2026, 9, 1), nil, nil); err != nil {
		t.Fatalf("SetManualDiscount: %v", err)
	}
	if len(repo.updates) != 1 || repo.updates[0].generalManual != nil || repo.updates[0].telegramManual != nil {
		t.Errorf("сброс должен передать nil: %+v", repo.updates)
	}
	if got := uc.Snapshot()[1].Lots[0].GeneralManual; got != nil {
		t.Errorf("кэш general_manual = %v, want nil после сброса", got)
	}
}

func TestSetManualDiscountValidation(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	uc := newTestUC(repo, nil)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	cases := []struct {
		name string
		gen  *int16
		tg   *int16
	}{
		{"генерал больше 100", new(int16(101)), nil},
		{"телеграм меньше 0", nil, new(int16(-1))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := uc.SetManualDiscount(context.Background(), "p1", d(2026, 9, 1), tc.gen, tc.tg); err == nil {
				t.Fatal("want validation error, got nil")
			}
			if len(repo.updates) != 0 {
				t.Fatal("UPDATE не должен был дойти до репо")
			}
		})
	}
}

func TestSetManualDiscountProductNotFound(t *testing.T) {
	uc := newTestUC(&mockRepo{products: testStock()}, nil)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	if err := uc.SetManualDiscount(context.Background(), "nope", d(2026, 9, 1), new(int16(5)), nil); !errors.Is(err, stock.ErrProductNotFound) {
		t.Fatalf("want ErrProductNotFound, got %v", err)
	}
}

func TestSetManualDiscountLotNotFound(t *testing.T) {
	uc := newTestUC(&mockRepo{products: testStock()}, nil)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	if err := uc.SetManualDiscount(context.Background(), "p1", d(2030, 1, 1), new(int16(5)), nil); !errors.Is(err, stock.ErrLotNotFound) {
		t.Fatalf("want ErrLotNotFound, got %v", err)
	}
}

func TestSetManualDiscountRepoError(t *testing.T) {
	repo := &mockRepo{products: testStock(), updateErr: errors.New("update failed")}
	pub := &mockPub{}
	uc := newTestUC(repo, pub)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	err := uc.SetManualDiscount(context.Background(), "p1", d(2026, 9, 1), new(int16(5)), nil)
	if err == nil {
		t.Fatal("want repo error, got nil")
	}
	// Кэш не тронут, событие не опубликовано.
	if got := uc.Snapshot()[1].Lots[0].GeneralManual; got != nil {
		t.Errorf("кэш изменён при ошибке репо: %v", got)
	}
	if len(pub.events) != 0 {
		t.Errorf("события опубликованы при ошибке репо: %+v", pub.events)
	}
}

// --- «Обновить сроки»: замена остатков по сканам ---

// day — дата через n дней от сегодня (UTC-полночь, как normalizeDate).
func day(n int) time.Time {
	now := time.Now()
	return time.Date(now.Year(), now.Month(), now.Day()+n, 0, 0, 0, 0, time.UTC)
}

// codeItem собирает штрих-код куска (29 цифр) конкатенацией полей.
func codeItem(internalCode string, weight int, prod, exp time.Time) string {
	return internalCode + fmt.Sprintf("%05d", weight) + prod.Format("02012006") + exp.Format("02012006")
}

// codeBox собирает штрих-код коробки (33 цифры) конкатенацией полей.
func codeBox(internalCode string, weight, qty int, prod, exp time.Time) string {
	return internalCode + fmt.Sprintf("%06d", weight) + fmt.Sprintf("%03d", qty) + prod.Format("02012006") + exp.Format("02012006")
}

func replaceRepo() *mockRepo {
	prod := day(-10)
	return &mockRepo{
		products: []stock.Product{
			{
				ID: "p1", InternalCode: "10100001", Name: "Хлеб", GroupName: "Хлебобулочные",
				Lots: []stock.Lot{
					{BestBefore: day(1), Qty: 2, General: new(int16(5)), GeneralManual: new(int16(3)), TelegramManual: new(int16(7))},
					{BestBefore: day(5), Qty: 5, Telegram: new(int16(20))},
					{BestBefore: day(10), Qty: 10, ProducedOn: &prod},
				},
			},
		},
		catalog: map[string]stock.Product{
			"10100001": {ID: "p1", InternalCode: "10100001", Name: "Хлеб", GroupName: "Хлебобулочные"},
			"20100002": {ID: "p2", InternalCode: "20100002", Name: "Молоко", GroupName: "Молочные"},
			"10100003": {ID: "p3", InternalCode: "10100003", Name: "Сыр", GroupName: "Молочные"},
		},
	}
}

func TestReplaceStock(t *testing.T) {
	repo := replaceRepo()
	pub := &mockPub{}
	uc := newTestUC(repo, pub)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	// Кусок + коробка одного товара на один срок: qty = 1 + 10 = 11.
	// Лоты 05.09 и 10.09 не отсканированы — будут удалены.
	err := uc.ReplaceStock(context.Background(), ReplaceRequest{
		Scans: []string{
			codeItem("10100001", 250, day(-10), day(1)),
			codeBox("10100001", 2500, 10, day(-10), day(1)),
		},
	})
	if err != nil {
		t.Fatalf("ReplaceStock: %v", err)
	}

	// Репо получил: один товар, upsert лота day(1) с qty 11 и сохранёнными manual,
	// deletes двух неотсканированных лотов.
	if len(repo.writes) != 1 {
		t.Fatalf("writes: len = %d, want 1", len(repo.writes))
	}
	w := repo.writes[0]
	if w.ProductID != "p1" {
		t.Errorf("productID = %q, want p1", w.ProductID)
	}
	if len(w.Upserts) != 1 {
		t.Fatalf("upserts: len = %d, want 1", len(w.Upserts))
	}
	u := w.Upserts[0]
	if !u.BestBefore.Equal(day(1)) || u.Qty != 11 {
		t.Errorf("upsert: (%s, qty %d), want (day(1), 11)", u.BestBefore.Format(time.DateOnly), u.Qty)
	}
	if u.GeneralManual == nil || *u.GeneralManual != 3 || u.TelegramManual == nil || *u.TelegramManual != 7 {
		t.Errorf("manual-скидки неистёкшего лота должны сохраниться: %v/%v", u.GeneralManual, u.TelegramManual)
	}
	if len(w.Deletes) != 2 {
		t.Fatalf("deletes: len = %d, want 2", len(w.Deletes))
	}

	// Кэш: остался один лот с суммой сканов и скидками.
	snap := uc.Snapshot()
	if len(snap) != 1 {
		t.Fatalf("кэш: товаров %d, want 1", len(snap))
	}
	lots := snap[0].Lots
	if len(lots) != 1 || lots[0].Qty != 11 || !lots[0].BestBefore.Equal(day(1)) {
		t.Errorf("кэш p1: %+v", lots)
	}
	if lots[0].GeneralManual == nil || *lots[0].GeneralManual != 3 {
		t.Errorf("кэш general_manual = %v, want 3", lots[0].GeneralManual)
	}
}

// События замены: сначала удаления (05.09, 10.09), потом upsert с суммой.
// Пустой батч в режиме одного товара — «остатка нет»: все лоты товара
// удаляются. Бывает, что на остатке висит 1 шт., а по факту её нет (приёмку
// забыли отсканировать) — раньше такой товар нельзя было обнулить вовсе.
// По группе пустой батч остаётся ошибкой: он обнулил бы весь вид
// (решение владельца 03.11.2026).
func TestReplaceStockWithoutScansZeroesProduct(t *testing.T) {
	repo := replaceRepo()
	uc := newTestUC(repo, &mockPub{})
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	if err := uc.ReplaceStock(context.Background(), ReplaceRequest{ExpectedProductID: "p1"}); err != nil {
		t.Fatalf("ReplaceStock без сканов: %v", err)
	}
	if len(repo.writes) != 1 {
		t.Fatalf("writes: len = %d, want 1", len(repo.writes))
	}
	w := repo.writes[0]
	if w.ProductID != "p1" {
		t.Errorf("productID = %q, want p1", w.ProductID)
	}
	if len(w.Upserts) != 0 {
		t.Errorf("upserts: len = %d, want 0 (остатка нет)", len(w.Upserts))
	}
	if len(w.Deletes) == 0 {
		t.Errorf("лоты не удалены: %+v", w)
	}

	snap := uc.Snapshot()
	if len(snap) != 1 || len(snap[0].Lots) != 0 {
		t.Errorf("кэш: %+v, want товар без лотов", snap)
	}

	if err := uc.ReplaceStock(context.Background(), ReplaceRequest{}); err == nil {
		t.Error("пустой батч без товара: ошибки нет, а по группе обнулять нельзя")
	}
}

func TestReplaceStockPublishesEvents(t *testing.T) {
	repo := replaceRepo()
	pub := &mockPub{}
	uc := newTestUC(repo, pub)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	err := uc.ReplaceStock(context.Background(), ReplaceRequest{
		Scans: []string{
			codeItem("10100001", 250, day(-10), day(1)),
			codeBox("10100001", 2500, 10, day(-10), day(1)),
		},
	})
	if err != nil {
		t.Fatalf("ReplaceStock: %v", err)
	}

	if len(pub.events) != 3 {
		t.Fatalf("событий: %d, want 3", len(pub.events))
	}
	if pub.events[0].Kind != stock.EventLotDelete || !pub.events[0].BestBefore.Equal(day(5)) {
		t.Errorf("событие 1: %+v", pub.events[0])
	}
	if pub.events[1].Kind != stock.EventLotDelete || !pub.events[1].BestBefore.Equal(day(10)) {
		t.Errorf("событие 2: %+v", pub.events[1])
	}
	if pub.events[2].Kind != stock.EventLotUpsert || pub.events[2].Lot == nil || pub.events[2].Lot.Qty != 11 {
		t.Errorf("событие 3: %+v", pub.events[2])
	}
}

func TestReplaceStockExpiredClearsManual(t *testing.T) {
	repo := replaceRepo()
	// Истёкший лот (вчера) с ручной скидкой — в сканах: скидка должна сброситься.
	repo.products[0].Lots = append(repo.products[0].Lots,
		stock.Lot{BestBefore: day(-1), Qty: 3, GeneralManual: new(int16(50)), TelegramManual: new(int16(50))})
	uc := newTestUC(repo, &mockPub{})
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	err := uc.ReplaceStock(context.Background(), ReplaceRequest{
		Scans: []string{codeItem("10100001", 250, day(-10), day(-1))},
	})
	if err != nil {
		t.Fatalf("ReplaceStock: %v", err)
	}

	u := repo.writes[0].Upserts[0]
	if u.GeneralManual != nil || u.TelegramManual != nil {
		t.Errorf("manual истёкшего лота должны сброситься: %v/%v", u.GeneralManual, u.TelegramManual)
	}
}

// Метка источника (discount_source) — свойство лота, а не скана: «Обновить
// сроки» не должно гасить подсветку в кэше (в БД ReplaceStockLots колонку
// тоже не трогает).
func TestReplaceStockKeepsDiscountSource(t *testing.T) {
	repo := replaceRepo()
	repo.products[0].Lots[0].DiscountSource = stock.DiscountSourceExpiry
	uc := newTestUC(repo, &mockPub{})
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	if err := uc.ReplaceStock(context.Background(), ReplaceRequest{
		Scans: []string{codeItem("10100001", 250, day(-10), day(1))},
	}); err != nil {
		t.Fatalf("ReplaceStock: %v", err)
	}

	lots := uc.Snapshot()[0].Lots
	if len(lots) != 1 || !lots[0].BestBefore.Equal(day(1)) {
		t.Fatalf("кэш p1: %+v", lots)
	}
	if lots[0].DiscountSource != stock.DiscountSourceExpiry {
		t.Errorf("метка источника потеряна заменой: %q, want %q", lots[0].DiscountSource, stock.DiscountSourceExpiry)
	}
}

// TestMergeLotsKeepsCurrentEngineDiscount — скидки движка и метку источника
// слияние берёт из ТЕКУЩЕГО кэша, а не из плана: план замены собран раньше, и
// расчёт скидок мог записать новое значение в промежутке. Если бы план нёс своё
// (устаревшее) значение, кэш разошёлся бы с БД до следующей записи.
func TestMergeLotsKeepsCurrentEngineDiscount(t *testing.T) {
	general, telegram, manual := int16(30), int16(20), int16(10)
	cache := []stock.Lot{{
		BestBefore:     day(1),
		Qty:            5,
		General:        &general,
		Telegram:       &telegram,
		GeneralManual:  &manual,
		DiscountSource: stock.DiscountSourceSurplus,
	}}
	// План без движковых колонок: замена несёт количество и ручные скидки
	// (их сохраняет targetLot), движковые — не несёт.
	plan := &replacePlan{upserts: []stock.Lot{{BestBefore: day(1), Qty: 9, GeneralManual: &manual}}}

	got := mergeLots(cache, plan)
	if len(got) != 1 {
		t.Fatalf("слияние: %+v", got)
	}
	if got[0].Qty != 9 {
		t.Errorf("количество из плана %d, want 9", got[0].Qty)
	}
	if got[0].General == nil || *got[0].General != 30 || got[0].Telegram == nil || *got[0].Telegram != 20 {
		t.Errorf("движковая скидка взята не из кэша: %+v", got[0])
	}
	if got[0].DiscountSource != stock.DiscountSourceSurplus {
		t.Errorf("метка источника %q, want %q", got[0].DiscountSource, stock.DiscountSourceSurplus)
	}
	if got[0].GeneralManual == nil || *got[0].GeneralManual != 10 {
		t.Errorf("ручная скидка из плана %v, want 10 (её сохраняет замена)", got[0].GeneralManual)
	}
}

// TestMergeLotsResultNeverNil — пустой результат слияния — пустой МАССИВ,
// не nil: lots в JSON обязан быть [] (клиент итерирует p.lots.length).
func TestMergeLotsResultNeverNil(t *testing.T) {
	cases := []struct {
		name string
		lots []stock.Lot
		plan *replacePlan
	}{
		{name: "nil-лоты и пустой план", lots: nil, plan: &replacePlan{}},
		{name: "nil-лоты и удаление", lots: nil, plan: &replacePlan{deletes: []time.Time{day(1)}}},
		{name: "пустые лоты и пустой план", lots: []stock.Lot{}, plan: &replacePlan{}},
	}
	for _, tc := range cases {
		if got := mergeLots(tc.lots, tc.plan); got == nil {
			t.Errorf("%s: mergeLots вернул nil, want пустой массив", tc.name)
		}
	}
}

func TestReplaceStockNewProduct(t *testing.T) {
	repo := replaceRepo() // p3 в каталоге, в кэше нет (нет лотов)
	pub := &mockPub{}
	uc := newTestUC(repo, pub)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	err := uc.ReplaceStock(context.Background(), ReplaceRequest{
		Scans: []string{codeItem("10100003", 200, day(-5), day(7))},
	})
	if err != nil {
		t.Fatalf("ReplaceStock: %v", err)
	}

	if len(repo.writes) != 1 || repo.writes[0].ProductID != "p3" {
		t.Fatalf("writes: %+v", repo.writes)
	}
	// Товар появился в кэше с лотом, byCode пополнен.
	snap := uc.Snapshot()
	if len(snap) != 2 || snap[0].Name != "Сыр" {
		t.Fatalf("кэш: %+v", snap)
	}
	if len(snap[0].Lots) != 1 || snap[0].Lots[0].Qty != 1 || !snap[0].Lots[0].BestBefore.Equal(day(7)) {
		t.Errorf("лот p3: %+v", snap[0].Lots)
	}
	if id, ok := uc.byCode["10100003"]; !ok || id != "p3" {
		t.Errorf("byCode[10100003] = %q, %v; want p3, true", id, ok)
	}
	// Событие лота нового товара опубликовано.
	if len(pub.events) != 1 || pub.events[0].ProductID != "p3" {
		t.Errorf("события: %+v", pub.events)
	}
}

func TestReplaceStockConstraintProduct(t *testing.T) {
	repo := replaceRepo()
	uc := newTestUC(repo, nil)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	// Страница открыта по p1, а отсканирован код p2.
	err := uc.ReplaceStock(context.Background(), ReplaceRequest{
		Scans:             []string{codeItem("20100002", 250, day(-10), day(1))},
		ExpectedProductID: "p1",
	})
	if !errors.Is(err, stock.ErrScanProductMismatch) {
		t.Fatalf("want ErrScanProductMismatch, got %v", err)
	}
	if len(repo.writes) != 0 {
		t.Fatal("репо не должен был вызываться")
	}
}

func TestReplaceStockConstraintGroup(t *testing.T) {
	repo := replaceRepo()
	uc := newTestUC(repo, nil)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	// Группа 021, а код 20100002 (группа 010 по индексам 1..3).
	err := uc.ReplaceStock(context.Background(), ReplaceRequest{
		Scans:             []string{codeItem("20100002", 250, day(-10), day(1))},
		ExpectedGroupCode: "021",
	})
	if !errors.Is(err, stock.ErrScanGroupMismatch) {
		t.Fatalf("want ErrScanGroupMismatch, got %v", err)
	}
	if len(repo.writes) != 0 {
		t.Fatal("репо не должен был вызываться")
	}
}

func TestReplaceStockProductNotFound(t *testing.T) {
	repo := replaceRepo()
	uc := newTestUC(repo, nil)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	err := uc.ReplaceStock(context.Background(), ReplaceRequest{
		Scans: []string{codeItem("10555555", 250, day(-10), day(1))},
	})
	if !errors.Is(err, stock.ErrProductNotFound) {
		t.Fatalf("want ErrProductNotFound, got %v", err)
	}
	if len(repo.writes) != 0 {
		t.Fatal("репо не должен был вызываться")
	}
}

func TestReplaceStockNotInternal(t *testing.T) {
	uc := newTestUC(replaceRepo(), nil)
	if err := uc.ReplaceStock(context.Background(), ReplaceRequest{
		Scans: []string{"1234567890"}, // 10 цифр — не внутренний
	}); !errors.Is(err, stock.ErrScanNotInternal) {
		t.Fatalf("want ErrScanNotInternal, got %v", err)
	}
}

func TestReplaceStockEmpty(t *testing.T) {
	uc := newTestUC(replaceRepo(), nil)
	if err := uc.ReplaceStock(context.Background(), ReplaceRequest{}); err == nil {
		t.Fatal("want error for empty scans, got nil")
	}
}

func TestReplaceStockRepoError(t *testing.T) {
	repo := replaceRepo()
	repo.writeErr = errors.New("tx failed")
	pub := &mockPub{}
	uc := newTestUC(repo, pub)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	err := uc.ReplaceStock(context.Background(), ReplaceRequest{
		Scans: []string{codeItem("10100001", 250, day(-10), day(1))},
	})
	if err == nil {
		t.Fatal("want repo error, got nil")
	}
	// Кэш не тронут, событий нет.
	snap := uc.Snapshot()
	if len(snap[0].Lots) != 3 {
		t.Errorf("кэш изменён при ошибке репо: %+v", snap[0].Lots)
	}
	if len(pub.events) != 0 {
		t.Errorf("события при ошибке репо: %+v", pub.events)
	}
}

// --- вид инвентаризации: замена по сканам + обнуление неотсканированных ---

// inventoryRepo — стенд «вида инвентаризации»: два товара с лотами в кэше
// (p1, p2) и один товар каталога без лотов (p3). catalog — карта по кодам вида,
// её отдаёт LoadProductsByCodes (грузит ТОЛЬКО запрошенные коды, поэтому код
// вне вида в неё не попадает).
func inventoryRepo() *mockRepo {
	prod := day(-9)
	return &mockRepo{
		products: []stock.Product{
			{
				ID: "p1", InternalCode: "10100001", Name: "Хлеб", GroupName: "Хлебобулочные",
				Lots: []stock.Lot{
					{BestBefore: day(1), Qty: 2, GeneralManual: new(int16(3))},
					{BestBefore: day(5), Qty: 5},
				},
			},
			{
				ID: "p2", InternalCode: "20100002", Name: "Молоко", GroupName: "Молочные",
				Lots: []stock.Lot{
					{BestBefore: day(3), Qty: 7, ProducedOn: &prod},
					{BestBefore: day(9), Qty: 4},
				},
			},
			// В кэше каталога, но без лотов: страница показывает весь ассортимент.
			{ID: "p3", InternalCode: "30100003", Name: "Сыр", GroupName: "Молочные"},
		},
		catalog: map[string]stock.Product{
			"10100001": {ID: "p1", InternalCode: "10100001", Name: "Хлеб", GroupName: "Хлебобулочные"},
			"20100002": {ID: "p2", InternalCode: "20100002", Name: "Молоко", GroupName: "Молочные"},
			"30100003": {ID: "p3", InternalCode: "30100003", Name: "Сыр", GroupName: "Молочные"},
		},
	}
}

// TestReplaceInventoryLots — замена остатков «вида инвентаризации»: код вида со
// сканами получает лоты ровно по сканам. Обнуление кода без сканов — в
// TestReplaceInventoryLotsZeroesUnscanned, кейсы «писать нечего» — в
// TestReplaceInventoryLotsSkipped, смешанный вид — в TestReplaceInventoryLotsMixed.
func TestReplaceInventoryLots(t *testing.T) {
	// 1. Сканы заменяют лоты просканированного товара: qty = сумма сканов по
	// сроку, неотсканированный срок удаляется, ручная скидка неистёкшего лота
	// сохраняется.
	t.Run("сканы заменяют лоты просканированного товара", func(t *testing.T) {
		repo := inventoryRepo()
		pub := &mockPub{}
		uc := newDiscountsUC(t, repo, pub)

		// Кусок (qty 1) + коробка (qty 10) на срок day(1): итог 11.
		if err := uc.ReplaceInventoryLots(context.Background(),
			[]string{"10100001"},
			[]string{
				codeItem("10100001", 250, day(-10), day(1)),
				codeBox("10100001", 2500, 10, day(-10), day(1)),
			},
		); err != nil {
			t.Fatalf("ReplaceInventoryLots: %v", err)
		}

		if repo.replaceCalls != 1 {
			t.Fatalf("ReplaceStockLots вызван %d раз, want 1", repo.replaceCalls)
		}
		if len(repo.writes) != 1 || repo.writes[0].ProductID != "p1" {
			t.Fatalf("writes = %+v, want одну запись p1", repo.writes)
		}
		w := repo.writes[0]
		if len(w.Upserts) != 1 {
			t.Fatalf("upserts = %+v, want один лот day(1)", w.Upserts)
		}
		if !w.Upserts[0].BestBefore.Equal(day(1)) || w.Upserts[0].Qty != 11 {
			t.Errorf("upsert = (%s qty %d), want (day(1), 11)",
				w.Upserts[0].BestBefore.Format(time.DateOnly), w.Upserts[0].Qty)
		}
		if w.Upserts[0].GeneralManual == nil || *w.Upserts[0].GeneralManual != 3 {
			t.Errorf("ручная скидка неистёкшего лота = %v, want 3", w.Upserts[0].GeneralManual)
		}
		if len(w.Deletes) != 1 || !w.Deletes[0].Equal(day(5)) {
			t.Errorf("deletes = %v, want [day(5)]", w.Deletes)
		}

		// Кэш p1: остался ровно один лот с суммой сканов.
		snap := findTestProduct(uc.Snapshot(), "p1")
		if len(snap.Lots) != 1 || !snap.Lots[0].BestBefore.Equal(day(1)) || snap.Lots[0].Qty != 11 {
			t.Errorf("кэш p1 = %+v, want [day(1) qty 11]", snap.Lots)
		}
	})
}

// TestReplaceInventoryLotsZeroesUnscanned — код вида без сканов обнуляется: все его
// лоты удаляются, в БД уходят Deletes по всем срокам, upsert'ов нет, события —
// только lot_delete.
func TestReplaceInventoryLotsZeroesUnscanned(t *testing.T) {
	// 2. Код вида без сканов обнуляется: все его лоты удаляются, в БД уходят
	// Deletes по всем срокам, upsert'ов нет, события — только lot_delete.
	t.Run("код без сканов обнуляется", func(t *testing.T) {
		repo := inventoryRepo()
		pub := &mockPub{}
		uc := newDiscountsUC(t, repo, pub)

		if err := uc.ReplaceInventoryLots(context.Background(),
			[]string{"20100002"}, nil,
		); err != nil {
			t.Fatalf("ReplaceInventoryLots: %v", err)
		}

		if len(repo.writes) != 1 {
			t.Fatalf("writes = %+v, want одну запись p2", repo.writes)
		}
		w := repo.writes[0]
		if w.ProductID != "p2" {
			t.Errorf("productID = %q, want p2", w.ProductID)
		}
		if len(w.Upserts) != 0 {
			t.Errorf("upserts = %+v, want пусто (обнуление)", w.Upserts)
		}
		if len(w.Deletes) != 2 || !w.Deletes[0].Equal(day(3)) || !w.Deletes[1].Equal(day(9)) {
			t.Errorf("deletes = %v, want [day(3) day(9)]", w.Deletes)
		}

		// Кэш p2: лотов не осталось. mergeLots кладёт пустой МАССИВ, а не nil
		// («lots в JSON обязан быть []»), поэтому проверяем сам кэш: Snapshot
		// копирует срез через append([]stock.Lot(nil), ...) и схлопывает
		// пустой непустой-по-адресу срез в nil (см. отчёт: p2.Lots в снапшоте
		// выходит nil). Здесь важно, что лотов нет.
		uc.mu.RLock()
		cached := uc.cache["p2"].Lots
		uc.mu.RUnlock()
		if cached == nil || len(cached) != 0 {
			t.Errorf("кэш p2.Lots = %#v (nil=%v), want []stock.Lot{} (не nil)", cached, cached == nil)
		}
		if snap := findTestProduct(uc.Snapshot(), "p2"); len(snap.Lots) != 0 {
			t.Errorf("снапшот p2.Lots = %+v, want пусто", snap.Lots)
		}

		// События: по удалению на каждый срок, и только они.
		if len(pub.events) != 2 {
			t.Fatalf("событий %d, want 2", len(pub.events))
		}
		for _, e := range pub.events {
			if e.Kind != stock.EventLotDelete || e.ProductID != "p2" {
				t.Errorf("событие = %+v, want lot_delete p2", e)
			}
		}

		if got := lotQty(t, uc, "p2", day(3)); got != -1 {
			t.Errorf("лот p2 day(3) = %d, want лота нет (обнулён)", got)
		}
	})
}

// TestReplaceInventoryLotsSkipped — кейсы «писать нечего»: пустой план товара
// (нет лотов и нет сканов), пустой список кодов, дубли/пробельные коды и скан с
// кодом вне вида (ошибка до любой записи).
func TestReplaceInventoryLotsSkipped(t *testing.T) {
	// 3. Товар без лотов в кэше и без сканов не дёргает репозиторий/наблюдателей:
	// пустой план (ни upsert'ов, ни удалений) отфильтрован — если в виде только
	// такие товары, ReplaceStockLots не вызывается вообще.
	t.Run("товар без лотов и без сканов ничего не трогает", func(t *testing.T) {
		repo := inventoryRepo()
		pub := &mockPub{}
		uc := newDiscountsUC(t, repo, pub)
		ds := &mockDayState{}
		uc.dayState = ds

		if err := uc.ReplaceInventoryLots(context.Background(),
			[]string{"30100003"}, nil,
		); err != nil {
			t.Fatalf("ReplaceInventoryLots: %v", err)
		}

		if repo.replaceCalls != 0 {
			t.Errorf("ReplaceStockLots вызван %d раз, want 0 (пустой план отфильтрован)", repo.replaceCalls)
		}
		if len(repo.writes) != 0 {
			t.Errorf("writes = %+v, want пусто", repo.writes)
		}
		if len(pub.events) != 0 {
			t.Errorf("события = %+v, want пусто", pub.events)
		}
		if len(ds.calls) != 0 {
			t.Errorf("daystate = %v, want пусто", ds.calls)
		}
	})

	// 4. Пустой список кодов (в т.ч. пробельные) → nil и ни одного обращения к
	// репозиторию: ранний выход до LoadProductsByCodes, сканы не разбираются.
	t.Run("пустой список кодов — no-op", func(t *testing.T) {
		repo := inventoryRepo()
		pub := &mockPub{}
		uc := newDiscountsUC(t, repo, pub)

		if err := uc.ReplaceInventoryLots(context.Background(),
			[]string{"", "   "},
			[]string{codeItem("10100001", 250, day(-10), day(1))},
		); err != nil {
			t.Fatalf("ReplaceInventoryLots: %v, want nil", err)
		}

		if repo.loadByCodesCalls != 0 || repo.replaceCalls != 0 {
			t.Errorf("обращения к репозиторию: byCodes=%d replace=%d, want 0/0",
				repo.loadByCodesCalls, repo.replaceCalls)
		}
		if len(pub.events) != 0 {
			t.Errorf("события = %+v, want пусто", pub.events)
		}
	})

	// 5. Скан с кодом ВНЕ списка кодов вида → ошибка: карта грузится только по
	// кодам вида, поэтому чужой код в группировке не находится. Запись атомарна —
	// репозиторий не получает ни одной правки.
	t.Run("скан вне вида — ошибка и ничего не записано", func(t *testing.T) {
		repo := inventoryRepo()
		pub := &mockPub{}
		uc := newDiscountsUC(t, repo, pub)

		err := uc.ReplaceInventoryLots(context.Background(),
			[]string{"10100001"}, // в виде только хлеб
			[]string{codeItem("20100002", 250, day(-10), day(1))}, // отсканировано молоко
		)
		if !errors.Is(err, stock.ErrProductNotFound) {
			t.Fatalf("err = %v, want stock.ErrProductNotFound", err)
		}
		if repo.replaceCalls != 0 || len(repo.writes) != 0 {
			t.Errorf("запись при ошибке: replace=%d writes=%+v, want 0/пусто", repo.replaceCalls, repo.writes)
		}
		if len(pub.events) != 0 {
			t.Errorf("события при ошибке = %+v, want пусто", pub.events)
		}
		// Кэш не тронут.
		if got := lotQty(t, uc, "p1", day(5)); got != 5 {
			t.Errorf("кэш p1 day(5) qty = %d, want 5 (не изменён)", got)
		}
	})

	// 6. Дубли и пробельные коды в codes сворачиваются: на товар — один план,
	// одна запись ProductWrite (иначе дубликат дал бы два плана и двойную запись).
	t.Run("дубли и пробельные коды — один план на товар", func(t *testing.T) {
		repo := inventoryRepo()
		pub := &mockPub{}
		uc := newDiscountsUC(t, repo, pub)

		if err := uc.ReplaceInventoryLots(context.Background(),
			[]string{"10100001", " 10100001 ", "10100001"},
			[]string{codeItem("10100001", 250, day(-10), day(1))},
		); err != nil {
			t.Fatalf("ReplaceInventoryLots: %v", err)
		}

		if repo.replaceCalls != 1 {
			t.Errorf("ReplaceStockLots вызван %d раз, want 1", repo.replaceCalls)
		}
		if len(repo.writes) != 1 || repo.writes[0].ProductID != "p1" {
			t.Errorf("writes = %+v, want ровно одну запись p1", repo.writes)
		}
	})
}

// TestReplaceInventoryLotsMixed — общий случай вида: часть товаров со сканами,
// часть — без; все правки уходят ОДНИМ вызовом (одна транзакция на весь вид).
func TestReplaceInventoryLotsMixed(t *testing.T) {
	// 7. Общий случай вида: часть товаров со сканами, часть — без. Все правки
	// уходят ОДНИМ вызовом ReplaceStockLots (одна транзакция на весь вид).
	t.Run("смешанный вид — одна транзакция на все товары", func(t *testing.T) {
		repo := inventoryRepo()
		pub := &mockPub{}
		uc := newDiscountsUC(t, repo, pub)

		if err := uc.ReplaceInventoryLots(context.Background(),
			[]string{"10100001", "20100002"}, // p1 сканирован, p2 — нет
			[]string{codeItem("10100001", 250, day(-10), day(1))},
		); err != nil {
			t.Fatalf("ReplaceInventoryLots: %v", err)
		}

		if repo.replaceCalls != 1 {
			t.Fatalf("ReplaceStockLots вызван %d раз, want 1 (одна транзакция на вид)", repo.replaceCalls)
		}
		if len(repo.writes) != 2 {
			t.Fatalf("writes = %+v, want две записи (p1, p2)", repo.writes)
		}
		writesByProduct := map[string]stock.ProductWrite{}
		for _, w := range repo.writes {
			writesByProduct[w.ProductID] = w
		}
		p1, ok1 := writesByProduct["p1"]
		p2, ok2 := writesByProduct["p2"]
		if !ok1 || !ok2 {
			t.Fatalf("writes = %+v, want p1 и p2", repo.writes)
		}
		if len(p1.Upserts) != 1 || p1.Upserts[0].Qty != 1 || len(p1.Deletes) != 1 {
			t.Errorf("p1: %+v, want 1 upsert qty 1 + 1 delete", p1)
		}
		if len(p2.Upserts) != 0 || len(p2.Deletes) != 2 {
			t.Errorf("p2: %+v, want 0 upsert + 2 delete (обнуление)", p2)
		}
	})
}

// --- контекст страницы «Обновить сроки» ---

func TestUpdatePageContextProduct(t *testing.T) {
	repo := &mockRepo{productByID: map[string]stock.Product{
		"p1": {ID: "p1", InternalCode: "10100001", Name: "Хлеб"},
	}}
	uc := newTestUC(repo, nil)

	pc, err := uc.UpdatePageContext(context.Background(), "p1", "")
	if err != nil {
		t.Fatalf("UpdatePageContext: %v", err)
	}
	if pc.ProductID != "p1" || pc.Code != "10100001" || pc.Name != "Хлеб" || pc.GroupCode != "" {
		t.Errorf("контекст товара: %+v", pc)
	}
}

func TestUpdatePageContextProductNoCode(t *testing.T) {
	repo := &mockRepo{productByID: map[string]stock.Product{
		"p1": {ID: "p1", Name: "Без кода"},
	}}
	uc := newTestUC(repo, nil)
	if _, err := uc.UpdatePageContext(context.Background(), "p1", ""); err == nil {
		t.Fatal("want error for product without internal code")
	}
}

func TestUpdatePageContextGroup(t *testing.T) {
	repo := &mockRepo{groupNames: map[string]string{"021": "021 - Zozulinsky&Potseluev"}}
	uc := newTestUC(repo, nil)

	pc, err := uc.UpdatePageContext(context.Background(), "", "021")
	if err != nil {
		t.Fatalf("UpdatePageContext: %v", err)
	}
	if pc.GroupCode != "021" || pc.Name != "021 - Zozulinsky&Potseluev" || pc.ProductID != "" {
		t.Errorf("контекст группы: %+v", pc)
	}
}

func TestUpdatePageContextEmpty(t *testing.T) {
	uc := newTestUC(&mockRepo{}, nil)
	pc, err := uc.UpdatePageContext(context.Background(), "", "")
	if err != nil {
		t.Fatalf("UpdatePageContext: %v", err)
	}
	if pc != (PageContext{}) {
		t.Errorf("полное обновление: контекст должен быть пустым, got %+v", pc)
	}
}

func TestValidLengths(t *testing.T) {
	uc := newTestUC(&mockRepo{}, nil)
	got := uc.ValidLengths()
	if len(got) != 2 || got[0] != 29 || got[1] != 33 {
		t.Errorf("ValidLengths = %v, want [29 33]", got)
	}
}

func TestAcceptStock_AddsToExistingLot(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	pub := &mockPub{}
	uc := newTestUC(repo, pub)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	// Существующий срок 2026-09-01 (qty=2) — приёмка добавляет 3.
	err := uc.AcceptStock(context.Background(), []stock.LotIn{
		{ProductID: "p1", BestBefore: d(2026, 9, 1), Qty: 3},
	})
	if err != nil {
		t.Fatalf("AcceptStock: %v", err)
	}
	if len(repo.accepted) != 1 || repo.accepted[0].Qty != 3 {
		t.Fatalf("repo.accepted = %+v, want одна партия qty=3", repo.accepted)
	}

	snap := uc.Snapshot()
	var lot *stock.Lot
	for _, p := range snap {
		if p.ID == "p1" {
			for j := range p.Lots {
				if p.Lots[j].BestBefore.Equal(d(2026, 9, 1)) {
					lot = &p.Lots[j]
				}
			}
		}
	}
	if lot == nil || lot.Qty != 5 {
		t.Fatalf("лот 2026-09-01: %+v, want qty=5 (2+3)", lot)
	}

	if len(pub.events) != 1 || pub.events[0].Kind != stock.EventLotUpsert || pub.events[0].ProductID != "p1" {
		t.Fatalf("events = %+v, want один lot_upsert p1", pub.events)
	}
}

func TestAcceptStock_NewLot(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	uc := newTestUC(repo, &mockPub{})
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	// Новый срок — новая строка, лоты остаются отсортированными по датам.
	err := uc.AcceptStock(context.Background(), []stock.LotIn{
		{ProductID: "p1", BestBefore: d(2026, 9, 7), Qty: 4, ProducedOn: new(d(2026, 8, 30))},
	})
	if err != nil {
		t.Fatalf("AcceptStock: %v", err)
	}

	snap := uc.Snapshot()
	var lots []stock.Lot
	for _, p := range snap {
		if p.ID == "p1" {
			lots = p.Lots
		}
	}
	if len(lots) != 4 {
		t.Fatalf("p1 лотов = %d, want 4", len(lots))
	}
	if !lots[2].BestBefore.Equal(d(2026, 9, 7)) || lots[2].Qty != 4 {
		t.Fatalf("позиция нового лота: %+v, want 2026-09-07 qty=4 между 09-05 и 09-10", lots[2])
	}
}

func TestAcceptStock_ProductNotInCache(t *testing.T) {
	repo := &mockRepo{
		products: testStock(),
		productByID: map[string]stock.Product{
			"p9": {ID: "p9", InternalCode: "90900009", Name: "Новый товар"},
		},
	}
	pub := &mockPub{}
	uc := newTestUC(repo, pub)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	err := uc.AcceptStock(context.Background(), []stock.LotIn{
		{ProductID: "p9", BestBefore: d(2026, 9, 20), Qty: 1},
	})
	if err != nil {
		t.Fatalf("AcceptStock: %v", err)
	}

	snap := uc.Snapshot()
	var found *stock.Product
	for i := range snap {
		if snap[i].ID == "p9" {
			found = &snap[i]
		}
	}
	if found == nil || len(found.Lots) != 1 || found.Lots[0].Qty != 1 {
		t.Fatalf("товар p9 в кэше: %+v, want лот qty=1", found)
	}
	if id, ok := uc.byCode["90900009"]; !ok || id != "p9" {
		t.Errorf("byCode[90900009] = %q, %v; want p9", id, ok)
	}
	if len(pub.events) != 1 {
		t.Fatalf("events = %d, want 1", len(pub.events))
	}
}

func TestAcceptStock_ProducedOnCoalesce(t *testing.T) {
	repo := &mockRepo{products: testStock()} // p1 2026-09-10 с produced_on 2026-08-28
	uc := newTestUC(repo, nil)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	// Приёмка знает другую дату выработки — существующая не затирается.
	err := uc.AcceptStock(context.Background(), []stock.LotIn{
		{ProductID: "p1", BestBefore: d(2026, 9, 10), Qty: 1, ProducedOn: new(d(2026, 8, 1))},
	})
	if err != nil {
		t.Fatalf("AcceptStock: %v", err)
	}

	snap := uc.Snapshot()
	for _, p := range snap {
		if p.ID != "p1" {
			continue
		}
		for _, l := range p.Lots {
			if l.BestBefore.Equal(d(2026, 9, 10)) {
				if l.ProducedOn == nil || !l.ProducedOn.Equal(d(2026, 8, 28)) {
					t.Fatalf("produced_on = %v, want 2026-08-28 (существующая)", l.ProducedOn)
				}
				if l.Qty != 11 {
					t.Fatalf("qty = %d, want 11 (10+1)", l.Qty)
				}
			}
		}
	}
}

func TestAcceptStock_Validation(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	uc := newTestUC(repo, nil)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	cases := []struct {
		name string
		lots []stock.LotIn
	}{
		{"пустой список", nil},
		{"нет товара", []stock.LotIn{{BestBefore: d(2026, 9, 1), Qty: 1}}},
		{"qty = 0", []stock.LotIn{{ProductID: "p1", BestBefore: d(2026, 9, 1), Qty: 0}}},
		{"нет срока", []stock.LotIn{{ProductID: "p1", Qty: 1}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := uc.AcceptStock(context.Background(), tc.lots); err == nil {
				t.Fatal("ожидалась ошибка валидации")
			}
			if len(repo.accepted) != 0 {
				t.Fatalf("repo.accepted = %+v, репозиторий не должен вызываться", repo.accepted)
			}
		})
	}
}

func TestAcceptStock_RepoError(t *testing.T) {
	repo := &mockRepo{products: testStock(), acceptErr: errors.New("pg down")}
	uc := newTestUC(repo, nil)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	err := uc.AcceptStock(context.Background(), []stock.LotIn{
		{ProductID: "p1", BestBefore: d(2026, 9, 1), Qty: 1},
	})
	if err == nil {
		t.Fatal("ожидалась ошибка репозитория")
	}
}

// mockDayState — наблюдатель-заглушка состояния по дням: запоминает товары,
// может отдавать ошибку.
type mockDayState struct {
	calls []string
	err   error
}

func (m *mockDayState) OnStockChanged(_ context.Context, productID string) error {
	m.calls = append(m.calls, productID)
	if m.err != nil {
		return m.err
	}
	return nil
}

// Шов daystate: после каждой записи остатков наблюдатель вызывается по
// каждому уникальному товару; ошибка наблюдателя операцию не роняет.
func TestDayStateRecorder(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	ds := &mockDayState{}
	uc := newTestUC(repo, nil)
	uc.dayState = ds
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	// Приёмка: два лота одного товара + один другого → по одному вызову на товар.
	if err := uc.AcceptStock(context.Background(), []stock.LotIn{
		{ProductID: "p1", BestBefore: d(2026, 9, 1), Qty: 3},
		{ProductID: "p1", BestBefore: d(2026, 9, 2), Qty: 1},
		{ProductID: "p2", BestBefore: d(2026, 9, 1), Qty: 2},
	}); err != nil {
		t.Fatalf("AcceptStock: %v", err)
	}
	if len(ds.calls) != 2 || ds.calls[0] != "p1" || ds.calls[1] != "p2" {
		t.Errorf("AcceptStock: вызовы = %v, want [p1 p2]", ds.calls)
	}

	// Ручная скидка.
	ds.calls = nil
	if err := uc.SetManualDiscount(context.Background(), "p1", d(2026, 9, 1), new(int16(10)), nil); err != nil {
		t.Fatalf("SetManualDiscount: %v", err)
	}
	if len(ds.calls) != 1 || ds.calls[0] != "p1" {
		t.Errorf("SetManualDiscount: вызовы = %v, want [p1]", ds.calls)
	}

	// Ошибка наблюдателя не роняет операцию стока (вызов был, ошибка логируется).
	ds.err = errors.New("boom")
	ds.calls = nil
	if err := uc.AcceptStock(context.Background(), []stock.LotIn{
		{ProductID: "p1", BestBefore: d(2026, 9, 3), Qty: 1},
	}); err != nil {
		t.Fatalf("AcceptStock с ошибкой наблюдателя: %v", err)
	}
	if len(ds.calls) != 1 {
		t.Errorf("вызовов = %d, want 1", len(ds.calls))
	}
}

// Замена остатков («Обновить сроки») уведомляет daystate по каждому товару.
func TestDayStateRecorderReplace(t *testing.T) {
	repo := replaceRepo()
	ds := &mockDayState{}
	uc := newTestUC(repo, nil)
	uc.dayState = ds
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	if err := uc.ReplaceStock(context.Background(), ReplaceRequest{
		Scans: []string{codeItem("10100001", 250, day(-10), day(1))},
	}); err != nil {
		t.Fatalf("ReplaceStock: %v", err)
	}
	if len(ds.calls) != 1 || ds.calls[0] != "p1" {
		t.Errorf("замена: вызовы = %v, want [p1]", ds.calls)
	}
}

// TestPickStockDecrement — списание с остатка: лот уменьшается, событие
// lot_upsert, дефицита нет (уведомление складу не шлётся).
func TestPickStockDecrement(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	pub := &mockPub{}
	notify := &mockNotifier{}
	uc := NewStockUseCase(repo, pub, nil, notify)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	if err := uc.PickStock(context.Background(), []stock.PickLotIn{
		{ProductID: "p1", BestBefore: d(2026, 9, 5), Qty: 2},
	}); err != nil {
		t.Fatalf("PickStock: %v", err)
	}

	if len(repo.picked) != 1 || repo.picked[0].ProductID != "p1" || repo.picked[0].Qty != 2 {
		t.Errorf("repo.picked = %+v, want p1 qty 2", repo.picked)
	}

	// Кэш: лот 05.09 стал 3 (было 5).
	got := lotQty(t, uc, "p1", d(2026, 9, 5))
	if got != 3 {
		t.Errorf("лот 05.09 qty = %d, want 3", got)
	}
	if len(notify.texts) != 0 {
		t.Errorf("уведомления = %v, want пусто", notify.texts)
	}

	// Событие: lot_upsert c обновлённым лотом.
	if len(pub.events) != 1 {
		t.Fatalf("events = %d, want 1", len(pub.events))
	}
	e := pub.events[0]
	if e.Kind != stock.EventLotUpsert || e.ProductID != "p1" || e.Lot == nil || e.Lot.Qty != 3 {
		t.Errorf("event = %+v, want lot_upsert p1 qty 3", e)
	}
}

// TestPickStockToZeroDeletesLot — списание до нуля удаляет лот (lot_delete).
func TestPickStockToZeroDeletesLot(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	pub := &mockPub{}
	notify := &mockNotifier{}
	uc := NewStockUseCase(repo, pub, nil, notify)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	// Лот 01.09 — qty 2, списываем ровно 2.
	if err := uc.PickStock(context.Background(), []stock.PickLotIn{
		{ProductID: "p1", BestBefore: d(2026, 9, 1), Qty: 2},
	}); err != nil {
		t.Fatalf("PickStock: %v", err)
	}

	// Лот удалён из кэша (строка с qty 0 не живёт).
	snap := uc.Snapshot()
	p1 := findTestProduct(snap, "p1")
	for _, l := range p1.Lots {
		if l.BestBefore.Equal(d(2026, 9, 1)) {
			t.Errorf("лот 01.09 остался в кэше: %+v", l)
		}
	}

	if len(pub.events) != 1 {
		t.Fatalf("events = %d, want 1", len(pub.events))
	}
	e := pub.events[0]
	if e.Kind != stock.EventLotDelete || e.ProductID != "p1" || !e.BestBefore.Equal(d(2026, 9, 1)) {
		t.Errorf("event = %+v, want lot_delete p1 01.09", e)
	}
	if len(notify.texts) != 0 {
		t.Errorf("уведомления = %v, want пусто (дефицита нет)", notify.texts)
	}
}

// TestPickStockDeficitNotifiesGroup — остаток меньше списания: списывается до
// нуля, склад получает одно сообщение на группу.
func TestPickStockDeficitNotifiesGroup(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	pub := &mockPub{}
	notify := &mockNotifier{}
	uc := NewStockUseCase(repo, pub, nil, notify)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	// Лот 01.09 — qty 2, списываем 5 (дефицит 3).
	if err := uc.PickStock(context.Background(), []stock.PickLotIn{
		{ProductID: "p1", BestBefore: d(2026, 9, 1), Qty: 5},
	}); err != nil {
		t.Fatalf("PickStock: %v", err)
	}

	if len(notify.texts) != 1 || notify.texts[0] != "Необходимо обновить сроки по Хлебобулочные" {
		t.Errorf("notify.texts = %v", notify.texts)
	}

	// Лот удалён (списан до нуля), событие lot_delete.
	if len(pub.events) != 1 || pub.events[0].Kind != stock.EventLotDelete {
		t.Errorf("events = %+v, want lot_delete", pub.events)
	}
}

// TestPickStockMissingLotDeficit — лота с таким сроком нет вообще: списания
// нет, уведомление группе уходит, событий нет.
func TestPickStockMissingLotDeficit(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	pub := &mockPub{}
	notify := &mockNotifier{}
	uc := NewStockUseCase(repo, pub, nil, notify)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	if err := uc.PickStock(context.Background(), []stock.PickLotIn{
		{ProductID: "p1", BestBefore: d(2026, 9, 20), Qty: 1},
	}); err != nil {
		t.Fatalf("PickStock: %v", err)
	}

	if len(notify.texts) != 1 || notify.texts[0] != "Необходимо обновить сроки по Хлебобулочные" {
		t.Errorf("notify.texts = %v", notify.texts)
	}
	if len(pub.events) != 0 {
		t.Errorf("events = %+v, want пусто", pub.events)
	}
}

// TestPickStockDedupAndNormalize — дубликаты (товар, срок) суммируются, даты
// приводятся к UTC-полуночи (лот в кэше — локальная зона, ключ — UTC).
func TestPickStockDedupAndNormalize(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	pub := &mockPub{}
	notify := &mockNotifier{}
	uc := NewStockUseCase(repo, pub, nil, notify)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	local := time.Date(2026, time.September, 5, 12, 0, 0, 0, time.FixedZone("MSK", 3*3600))
	if err := uc.PickStock(context.Background(), []stock.PickLotIn{
		{ProductID: "p1", BestBefore: local, Qty: 1},
		{ProductID: "p1", BestBefore: d(2026, 9, 5), Qty: 2},
	}); err != nil {
		t.Fatalf("PickStock: %v", err)
	}

	// Одна запись в репо с qty 3 (дедуп), дата UTC-полночь.
	if len(repo.picked) != 1 {
		t.Fatalf("repo.picked = %+v, want 1 запись", repo.picked)
	}
	if repo.picked[0].Qty != 3 || !repo.picked[0].BestBefore.Equal(d(2026, 9, 5)) {
		t.Errorf("repo.picked[0] = %+v, want qty 3 на 05.09 UTC", repo.picked[0])
	}
}

// TestPickStockValidation — пустые/нулевые входные данные отклоняются до записи.
func TestPickStockValidation(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	uc := newTestUC(repo, nil)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	cases := []struct {
		name string
		lots []stock.PickLotIn
	}{
		{"пусто", nil},
		{"qty 0", []stock.PickLotIn{{ProductID: "p1", BestBefore: d(2026, 9, 1), Qty: 0}}},
		{"нет товара", []stock.PickLotIn{{BestBefore: d(2026, 9, 1), Qty: 1}}},
		{"нет срока", []stock.PickLotIn{{ProductID: "p1", Qty: 1}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := uc.PickStock(context.Background(), tc.lots); err == nil {
				t.Error("PickStock: err = nil, want ошибку валидации")
			}
			if len(repo.picked) != 0 {
				t.Errorf("repo.picked = %+v, want пусто", repo.picked)
			}
		})
	}
}

// TestPickStockRepoError — ошибка БД: операция не применяется к кэшу,
// событий и уведомлений нет.
func TestPickStockRepoError(t *testing.T) {
	repo := &mockRepo{products: testStock(), pickErr: errors.New("pg down")}
	pub := &mockPub{}
	notify := &mockNotifier{}
	uc := NewStockUseCase(repo, pub, nil, notify)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	err := uc.PickStock(context.Background(), []stock.PickLotIn{
		{ProductID: "p1", BestBefore: d(2026, 9, 5), Qty: 2},
	})
	if err == nil {
		t.Fatal("PickStock: err = nil, want ошибку репо")
	}
	if len(pub.events) != 0 {
		t.Errorf("events = %+v, want пусто", pub.events)
	}
	if len(notify.texts) != 0 {
		t.Errorf("notify.texts = %v, want пусто", notify.texts)
	}
	if q := lotQty(t, uc, "p1", d(2026, 9, 5)); q != 5 {
		t.Errorf("лот 05.09 qty = %d, want 5 (кэш не тронут)", q)
	}
}

// lotQty достаёт остаток лота из снапшота (helper для проверок кэша).
func lotQty(t *testing.T, uc *StockUseCase, productID string, bb time.Time) int64 {
	t.Helper()
	for _, p := range uc.Snapshot() {
		if p.ID != productID {
			continue
		}
		for _, l := range p.Lots {
			if l.BestBefore.Equal(bb) {
				return l.Qty
			}
		}
	}
	return -1
}

// findTestProduct ищет товар в снапшоте по id (helper для проверок кэша).
func findTestProduct(snap []stock.Product, id string) stock.Product {
	for _, p := range snap {
		if p.ID == id {
			return p
		}
	}
	return stock.Product{}
}

// testLot достаёт лот из снапшота по товару и сроку (helper проверок кэша).
func testLot(t *testing.T, uc *StockUseCase, productID string, bb time.Time) stock.Lot {
	t.Helper()
	for _, p := range uc.Snapshot() {
		if p.ID != productID {
			continue
		}
		for _, l := range p.Lots {
			if l.BestBefore.Equal(bb) {
				return l
			}
		}
	}
	t.Fatalf("лот (%s, %s) не найден в кэше", productID, bb.Format(time.DateOnly))
	return stock.Lot{}
}

// newDiscountsUC — юзкейс с прогретым кэшем из testStock (p1: лоты 01/05/10.09.2026).
func newDiscountsUC(t *testing.T, repo Repository, pub Publisher) *StockUseCase {
	t.Helper()
	uc := newTestUC(repo, pub)
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}
	return uc
}

// Шов записи SetDiscounts: порядок «БД → кэш → событие» — в момент записи в БД
// кэш ещё держит прежнее значение, а пришедшее событие несёт уже новое (кэш и
// публикация идут под одним mu, поэтому событие не может опередить кэш).
func TestSetDiscountsWritesDBThenCacheThenEvent(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	pub := &mockPub{}
	uc := newDiscountsUC(t, repo, pub)

	// Хук репозитория читает кэш до взятия mu юзкейсом — здесь это безопасно
	// (в отличие от публикации: она идёт под mu.Lock, Snapshot там же = дедлок).
	generalAtRepo := int16(-1)
	repo.onSetDiscounts = func() {
		if v := testLot(t, uc, "p1", d(2026, 9, 1)).General; v != nil {
			generalAtRepo = *v
		}
	}

	err := uc.SetDiscounts(context.Background(), []stock.DiscountWrite{
		{
			ProductID:  "p1",
			BestBefore: d(2026, 9, 1),
			General:    new(int16(40)),
			Telegram:   new(int16(10)),
		},
	})
	if err != nil {
		t.Fatalf("SetDiscounts: %v", err)
	}

	if len(repo.discounts) != 1 {
		t.Fatalf("repo.discounts = %d, want 1", len(repo.discounts))
	}
	if w := repo.discounts[0]; w.ProductID != "p1" || w.General == nil || *w.General != 40 ||
		w.Telegram == nil || *w.Telegram != 10 {
		t.Errorf("в БД ушло %+v, want p1 general 40 / telegram 10", w)
	}
	// При записи в БД кэш ещё держит прежнее значение лота 01.09 (5).
	if generalAtRepo != 5 {
		t.Errorf("кэш в момент записи в БД: general = %d, want 5 (старое)", generalAtRepo)
	}

	lot := testLot(t, uc, "p1", d(2026, 9, 1))
	if lot.General == nil || *lot.General != 40 || lot.Telegram == nil || *lot.Telegram != 10 {
		t.Errorf("кэш лота 01.09: general = %v, telegram = %v, want 40/10", lot.General, lot.Telegram)
	}
	if len(pub.events) != 1 {
		t.Fatalf("events = %d, want 1", len(pub.events))
	}
	e := pub.events[0]
	if e.Kind != stock.EventLotUpsert || e.ProductID != "p1" || e.Lot == nil ||
		e.Lot.General == nil || *e.Lot.General != 40 {
		t.Errorf("event = %+v, want lot_upsert p1 general 40", e)
	}
}

// Постоянная скидка поставщика (03.11.2026) — законные метка источника и
// владелец значения. До этой правки валидаторы знали только manual/expiry/
// surplus, и запись падала ЦЕЛИКОМ («скидки: неизвестный источник "permanent"»):
// постоянная скидка не ложилась в БД, а вместе с ней отменялся весь батч прохода.
func TestSetDiscountsAcceptsPermanentSource(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	uc := newDiscountsUC(t, repo, &mockPub{})

	percent := int16(5)
	if err := uc.SetDiscounts(context.Background(), []stock.DiscountWrite{{
		ProductID:    "p1",
		BestBefore:   d(2026, 9, 1),
		General:      &percent,
		Source:       stock.DiscountSourcePermanent,
		GeneralOwner: stock.DiscountOwnerPermanent,
	}}); err != nil {
		t.Fatalf("SetDiscounts с source/owner permanent: %v", err)
	}

	if len(repo.discounts) != 1 {
		t.Fatalf("repo.discounts = %d, want 1", len(repo.discounts))
	}
	if w := repo.discounts[0]; w.Source != stock.DiscountSourcePermanent ||
		w.GeneralOwner != stock.DiscountOwnerPermanent {
		t.Errorf("метка/владелец: %q/%q, want permanent/permanent", w.Source, w.GeneralOwner)
	}

	// Валидация не должна стать всеядной: опечатка по-прежнему отбивается.
	if err := uc.SetDiscounts(context.Background(), []stock.DiscountWrite{{
		ProductID:  "p1",
		BestBefore: d(2026, 9, 1),
		Source:     "permanentt",
	}}); err == nil {
		t.Error("опечатка в метке источника: ошибки нет, а в БД лёг бы чужой источник")
	}
}

// nil в DiscountWrite = скидка не задана (в БД NULL): в кэше поле обнуляется.
func TestSetDiscountsNilClearsCache(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	uc := newDiscountsUC(t, repo, &mockPub{})

	// p1, лот 05.09: Telegram 20 → снимаем обе скидки.
	if err := uc.SetDiscounts(context.Background(), []stock.DiscountWrite{{
		ProductID:  "p1",
		BestBefore: d(2026, 9, 5),
	}}); err != nil {
		t.Fatalf("SetDiscounts: %v", err)
	}

	if len(repo.discounts) != 1 {
		t.Fatalf("repo.discounts = %d, want 1", len(repo.discounts))
	}
	if w := repo.discounts[0]; w.General != nil || w.Telegram != nil {
		t.Errorf("в БД должны уйти NULL: general = %v, telegram = %v", w.General, w.Telegram)
	}
	lot := testLot(t, uc, "p1", d(2026, 9, 5))
	if lot.General != nil || lot.Telegram != nil {
		t.Errorf("кэш лота 05.09: general = %v, telegram = %v, want nil/nil", lot.General, lot.Telegram)
	}
}

// Невалидный батч: ошибка до записи — в БД ничего не уходит, кэш не меняется.
func TestSetDiscountsValidation(t *testing.T) {
	cases := []struct {
		name  string
		write stock.DiscountWrite
	}{
		{"скидка сайта 101", stock.DiscountWrite{ProductID: "p1", BestBefore: d(2026, 9, 1), General: new(int16(101))}},
		{"скидка ТГ -1", stock.DiscountWrite{ProductID: "p1", BestBefore: d(2026, 9, 1), Telegram: new(int16(-1))}},
		{"без товара", stock.DiscountWrite{BestBefore: d(2026, 9, 1), General: new(int16(10))}},
		{"без срока", stock.DiscountWrite{ProductID: "p1", General: new(int16(10))}},
		{"неизвестная метка источника", stock.DiscountWrite{ProductID: "p1", BestBefore: d(2026, 9, 1), General: new(int16(10)), Source: "expiryy"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := &mockRepo{products: testStock()}
			uc := newDiscountsUC(t, repo, &mockPub{})

			if err := uc.SetDiscounts(context.Background(), []stock.DiscountWrite{c.write}); err == nil {
				t.Fatal("ожидалась ошибка валидации")
			}
			if len(repo.discounts) != 0 {
				t.Errorf("в БД ушло %d записей, want 0", len(repo.discounts))
			}
			if got := testLot(t, uc, "p1", d(2026, 9, 1)).General; got == nil || *got != 5 {
				t.Errorf("кэш изменился: general = %v, want 5", got)
			}
		})
	}
}

// Пустой батч — штатная ситуация: без обращения к БД и без событий.
func TestSetDiscountsEmptyNoWork(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	pub := &mockPub{}
	uc := newDiscountsUC(t, repo, pub)

	if err := uc.SetDiscounts(context.Background(), nil); err != nil {
		t.Fatalf("SetDiscounts(nil): %v", err)
	}
	if len(repo.discounts) != 0 || len(pub.events) != 0 {
		t.Errorf("работы быть не должно: БД %d, события %d", len(repo.discounts), len(pub.events))
	}
}

// Ошибка БД: операция падает до кэша — кэш и события не меняются.
func TestSetDiscountsRepoErrorKeepsCache(t *testing.T) {
	repo := &mockRepo{products: testStock(), discountErr: errors.New("boom")}
	pub := &mockPub{}
	uc := newDiscountsUC(t, repo, pub)

	err := uc.SetDiscounts(context.Background(), []stock.DiscountWrite{{
		ProductID:  "p1",
		BestBefore: d(2026, 9, 1),
		General:    new(int16(40)),
	}})
	if err == nil {
		t.Fatal("ожидалась ошибка БД")
	}
	if got := testLot(t, uc, "p1", d(2026, 9, 1)).General; got == nil || *got != 5 {
		t.Errorf("кэш изменился: general = %v, want 5", got)
	}
	if len(pub.events) != 0 {
		t.Errorf("событий быть не должно: %d", len(pub.events))
	}
}

// Товара нет в кэше: карточка подгружается из каталога (лотов у неё нет),
// в БД уже записано — операция не роняется, событий по лоту нет.
func TestSetDiscountsProductOutsideCache(t *testing.T) {
	repo := &mockRepo{
		products:    testStock(),
		productByID: map[string]stock.Product{"p9": {ID: "p9", InternalCode: "30100009", Name: "Сыр", GroupName: "Молочные"}},
	}
	pub := &mockPub{}
	uc := newDiscountsUC(t, repo, pub)

	if err := uc.SetDiscounts(context.Background(), []stock.DiscountWrite{{
		ProductID:  "p9",
		BestBefore: d(2026, 9, 2),
		General:    new(int16(15)),
	}}); err != nil {
		t.Fatalf("SetDiscounts: %v", err)
	}

	if len(repo.discounts) != 1 {
		t.Fatalf("repo.discounts = %d, want 1", len(repo.discounts))
	}
	if len(pub.events) != 0 {
		t.Errorf("событий быть не должно (лота в кэше нет): %d", len(pub.events))
	}
	if p := findTestProduct(uc.Snapshot(), "p9"); p.ID != "p9" {
		t.Errorf("карточка p9 не появилась в кэше (Snapshot: %d товаров)", len(uc.Snapshot()))
	}
}

// Метка источника доходит до кэша и до БД, событие несёт её клиенту (клиент
// решает подсветку пары «значение + метка»).
func TestSetDiscountsSourceReachesCacheAndEvent(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	pub := &mockPub{}
	uc := newDiscountsUC(t, repo, pub)

	err := uc.SetDiscounts(context.Background(), []stock.DiscountWrite{{
		ProductID:  "p1",
		BestBefore: d(2026, 9, 1),
		General:    new(int16(20)),
		Source:     stock.DiscountSourceExpiry,
	}})
	if err != nil {
		t.Fatalf("SetDiscounts: %v", err)
	}

	if len(repo.discounts) != 1 {
		t.Fatalf("repo.discounts = %d, want 1", len(repo.discounts))
	}
	if w := repo.discounts[0]; w.Source != stock.DiscountSourceExpiry {
		t.Errorf("в БД ушла метка %q, want %q", w.Source, stock.DiscountSourceExpiry)
	}
	if got := testLot(t, uc, "p1", d(2026, 9, 1)).DiscountSource; got != stock.DiscountSourceExpiry {
		t.Errorf("кэш: метка %q, want %q", got, stock.DiscountSourceExpiry)
	}
	if len(pub.events) != 1 || pub.events[0].Lot == nil {
		t.Fatalf("events = %+v, want один lot_upsert", pub.events)
	}
	if got := pub.events[0].Lot.DiscountSource; got != stock.DiscountSourceExpiry {
		t.Errorf("событие: метка %q, want %q", got, stock.DiscountSourceExpiry)
	}
}

// Снятие скидки движком (пустая метка в правке) убирает и метку, и значение:
// кэш совпадает с БД (в БД NULL = метки нет).
func TestSetDiscountsEmptySourceClearsLabel(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	uc := newDiscountsUC(t, repo, &mockPub{})

	// Сначала избыток со своей меткой.
	if err := uc.SetDiscounts(context.Background(), []stock.DiscountWrite{{
		ProductID:  "p1",
		BestBefore: d(2026, 9, 10),
		General:    new(int16(10)),
		Source:     stock.DiscountSourceSurplus,
	}}); err != nil {
		t.Fatalf("SetDiscounts(избыток): %v", err)
	}
	if got := testLot(t, uc, "p1", d(2026, 9, 10)).DiscountSource; got != stock.DiscountSourceSurplus {
		t.Fatalf("подготовка: метка %q, want %q", got, stock.DiscountSourceSurplus)
	}

	// Избыток кончился: движок снимает значение и метку (пустая строка → NULL).
	repo.discounts = nil
	if err := uc.SetDiscounts(context.Background(), []stock.DiscountWrite{{
		ProductID:  "p1",
		BestBefore: d(2026, 9, 10),
	}}); err != nil {
		t.Fatalf("SetDiscounts(снятие): %v", err)
	}

	if len(repo.discounts) != 1 {
		t.Fatalf("repo.discounts = %d, want 1", len(repo.discounts))
	}
	if w := repo.discounts[0]; w.Source != "" || w.General != nil {
		t.Errorf("в БД ушло %+v, want пустую метку и NULL-скидку", w)
	}
	lot := testLot(t, uc, "p1", d(2026, 9, 10))
	if lot.DiscountSource != "" || lot.General != nil {
		t.Errorf("кэш: метка %q, general = %v, want \"\"/nil", lot.DiscountSource, lot.General)
	}
}

// Правка метки источника — это правка только plain-колонок: ручные скидки UI
// остаются на месте (и остаются приоритетнее движка).
func TestSetDiscountsSourceKeepsManual(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	uc := newDiscountsUC(t, repo, &mockPub{})

	if err := uc.SetManualDiscount(context.Background(), "p1", d(2026, 9, 1), new(int16(7)), new(int16(3))); err != nil {
		t.Fatalf("SetManualDiscount: %v", err)
	}
	if err := uc.SetDiscounts(context.Background(), []stock.DiscountWrite{{
		ProductID:  "p1",
		BestBefore: d(2026, 9, 1),
		General:    new(int16(20)),
		Source:     stock.DiscountSourceExpiry,
	}}); err != nil {
		t.Fatalf("SetDiscounts: %v", err)
	}

	lot := testLot(t, uc, "p1", d(2026, 9, 1))
	if lot.GeneralManual == nil || *lot.GeneralManual != 7 || lot.TelegramManual == nil || *lot.TelegramManual != 3 {
		t.Errorf("ручные скидки затёрты: %v/%v, want 7/3", lot.GeneralManual, lot.TelegramManual)
	}
	if lot.DiscountSource != stock.DiscountSourceExpiry {
		t.Errorf("метка = %q, want %q", lot.DiscountSource, stock.DiscountSourceExpiry)
	}
}

// Ручная правка из UI (SetManualDiscount) метку источника не трогает — её
// ставит и снимает только движок (шов SetDiscounts).
func TestSetManualDiscountKeepsSource(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	repo.products[0].Lots[0].DiscountSource = stock.DiscountSourceSurplus
	uc := newDiscountsUC(t, repo, &mockPub{})

	if err := uc.SetManualDiscount(context.Background(), "p1", d(2026, 9, 1), new(int16(15)), nil); err != nil {
		t.Fatalf("SetManualDiscount: %v", err)
	}

	if got := testLot(t, uc, "p1", d(2026, 9, 1)).DiscountSource; got != stock.DiscountSourceSurplus {
		t.Errorf("метка после ручной правки = %q, want %q", got, stock.DiscountSourceSurplus)
	}
}

// lotEvent — вызов слушателя шва: товар и признак роста остатка (grown).
type lotEvent struct {
	productID string
	grown     []time.Time // сроки лотов, у которых остаток вырос
}

// mockLotListener — слушатель-заглушка шва «лоты товара изменились»: копит
// вызовы (товар + признак роста) и умеет отдавать ошибку (проверка «ошибка
// слушателя не роняет запись»).
type mockLotListener struct {
	calls []lotEvent
	err   error
}

func (m *mockLotListener) OnLotsChanged(_ context.Context, productID string, grownLots []time.Time) error {
	m.calls = append(m.calls, lotEvent{productID: productID, grown: grownLots})
	return m.err
}

// sameLotEvent — сравнение события слушателя: сроки роста сравниваем по
// содержимому и порядку (приёмка шлёт сроки в порядке записи лотов).
func sameLotEvent(a, b lotEvent) bool {
	differ := a.productID != b.productID || len(a.grown) != len(b.grown)
	if differ {
		return false
	}
	for i := range a.grown {
		if !a.grown[i].Equal(b.grown[i]) {
			return false
		}
	}
	return true
}

// Шов событий Task 10: после КАЖДОЙ успешной записи слушатель получает товар
// (по разу на уникальный productID) — приёмка, списание, замена, ручная скидка
// и «просто»-скидки. Прогрев кэша событием не считается. Признак роста (grown)
// есть только у приёмки и замены остатков вверх: по нему расчёт скидок вправе
// заполнить пустое место ступенью по сроку, подбор такого права не даёт
// (решение владельца 30.09.2026).
func TestSetLotChangeListenerSeam(t *testing.T) {
	repo := &mockRepo{
		products: testStock(),
		catalog: map[string]stock.Product{
			"10100001": {ID: "p1", InternalCode: "10100001", Name: "Хлеб бородинский", GroupName: "Хлебобулочные"},
			"20100002": {ID: "p2", InternalCode: "20100002", Name: "Молоко", GroupName: "Молочные"},
		},
	}
	uc := newDiscountsUC(t, repo, &mockPub{})

	ls := &mockLotListener{}
	uc.SetLotChangeListener(ls)
	if len(ls.calls) != 0 {
		t.Fatalf("прогрев кэша не должен дёргать слушателя: %v", ls.calls)
	}

	// 1. Приёмка: два лота одного товара — один вызов слушателя.
	if err := uc.AcceptStock(context.Background(), []stock.LotIn{
		{ProductID: "p1", BestBefore: d(2026, 9, 5), Qty: 1},
		{ProductID: "p1", BestBefore: d(2026, 9, 20), Qty: 1},
	}); err != nil {
		t.Fatalf("AcceptStock: %v", err)
	}
	// 2. Списание другого товара.
	if err := uc.PickStock(context.Background(), []stock.PickLotIn{
		{ProductID: "p2", BestBefore: d(2026, 9, 3), Qty: 1},
	}); err != nil {
		t.Fatalf("PickStock: %v", err)
	}
	// 3. Ручная скидка из UI.
	if err := uc.SetManualDiscount(context.Background(), "p1", d(2026, 9, 10), new(int16(10)), nil); err != nil {
		t.Fatalf("SetManualDiscount: %v", err)
	}
	// 4. «Просто»-скидки по двум товарам.
	if err := uc.SetDiscounts(context.Background(), []stock.DiscountWrite{
		{ProductID: "p1", BestBefore: d(2026, 9, 1), General: new(int16(30))},
		{ProductID: "p2", BestBefore: d(2026, 9, 3), General: new(int16(30))},
	}); err != nil {
		t.Fatalf("SetDiscounts: %v", err)
	}
	// 5. Замена остатков по сканам.
	if err := uc.ReplaceStock(context.Background(), ReplaceRequest{
		Scans: []string{
			codeItem("10100001", 250, d(2026, 8, 20), d(2026, 9, 25)),
		},
	}); err != nil {
		t.Fatalf("ReplaceStock: %v", err)
	}

	want := []lotEvent{
		{productID: "p1", grown: []time.Time{d(2026, 9, 5), d(2026, 9, 20)}}, // 1. приёмка прибавила остаток
		{productID: "p2"},
		{productID: "p1"},
		{productID: "p1"},
		{productID: "p2"},
		{productID: "p1", grown: []time.Time{d(2026, 9, 25)}}, // 5. сканы: вырос только срок 25.09
	}
	if len(ls.calls) != len(want) {
		t.Fatalf("вызовы слушателя = %v, want %v", ls.calls, want)
	}
	for i := range want {
		if !sameLotEvent(ls.calls[i], want[i]) {
			t.Fatalf("вызовы слушателя = %v, want %v", ls.calls, want)
		}
	}
}

// Ошибка слушателя логируется и НЕ роняет запись: БД и кэш уже изменены,
// поэтому операция возвращает nil, а слушатель всё равно вызывается.
func TestLotChangeListenerErrorDoesNotBreakWrites(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	uc := newDiscountsUC(t, repo, &mockPub{})

	ls := &mockLotListener{err: errors.New("слушатель упал")}
	uc.SetLotChangeListener(ls)

	if err := uc.AcceptStock(context.Background(), []stock.LotIn{
		{ProductID: "p1", BestBefore: d(2026, 9, 5), Qty: 1},
	}); err != nil {
		t.Fatalf("AcceptStock при ошибке слушателя: %v", err)
	}
	if got := lotQty(t, uc, "p1", d(2026, 9, 5)); got != 6 {
		t.Errorf("лот 05.09 qty = %d, want 6 (запись должна пройти)", got)
	}

	if err := uc.SetDiscounts(context.Background(), []stock.DiscountWrite{
		{ProductID: "p2", BestBefore: d(2026, 9, 3), Telegram: new(int16(25))},
	}); err != nil {
		t.Fatalf("SetDiscounts при ошибке слушателя: %v", err)
	}
	if len(repo.discounts) != 1 {
		t.Errorf("в БД ушло %d записей, want 1", len(repo.discounts))
	}
	lot := testLot(t, uc, "p2", d(2026, 9, 3))
	if lot.Telegram == nil || *lot.Telegram != 25 {
		t.Errorf("кэш лота 03.09: telegram = %v, want 25", lot.Telegram)
	}

	want := []lotEvent{
		{productID: "p1", grown: []time.Time{d(2026, 9, 5)}}, // приёмка
		{productID: "p2"},
	}
	if len(ls.calls) != len(want) {
		t.Fatalf("вызовы слушателя = %v, want %v", ls.calls, want)
	}
	for i := range want {
		if !sameLotEvent(ls.calls[i], want[i]) {
			t.Fatalf("вызовы слушателя = %v, want %v", ls.calls, want)
		}
	}
}

// manualListener — слушатель, умеющий пересчитать пару СРАЗУ после ручной правки
// (ManualDiscountListener): окно скидок и правая колонка «Сроков» должны показать
// её немедленно, не ожидая минутного тика (решение владельца 29.09.2026).
type manualListener struct {
	mockLotListener

	manual []string
}

func (m *manualListener) OnManualDiscountChanged(_ context.Context, productID string) error {
	m.manual = append(m.manual, productID)
	return m.err
}

// Ручная скидка со страницы «Сроки» поднимает отдельное событие «пересчитать
// сейчас»: товар уходит и общему слушателю лотов, и тому, кто умеет немедленный
// пересчёт. Слушатель без этого умения (mockLotListener) работает как раньше.
func TestSetManualDiscountNotifiesManualListener(t *testing.T) {
	repo := &mockRepo{products: testStock()}
	uc := newTestUC(repo, &mockPub{})
	if err := uc.WarmUp(context.Background()); err != nil {
		t.Fatalf("WarmUp: %v", err)
	}

	ls := &manualListener{}
	uc.SetLotChangeListener(ls)

	if err := uc.SetManualDiscount(context.Background(), "p1", d(2026, 9, 1), nil, new(int16(30))); err != nil {
		t.Fatalf("SetManualDiscount: %v", err)
	}

	if len(ls.manual) != 1 || ls.manual[0] != "p1" {
		t.Errorf("немедленный пересчёт: %v, want [p1]", ls.manual)
	}
	if len(ls.calls) != 1 || ls.calls[0].productID != "p1" || len(ls.calls[0].grown) != 0 {
		t.Errorf("общее событие лотов: %v, want [p1 без роста: ручная правка остаток не прибавляет]", ls.calls)
	}
}

// TestEffectiveDiscount — правило effective-скидки колонок product_stock держим
// копией у себя (зеркала: daystate.EffectiveDiscount и SQL daystate_repo.go):
// ручная перекрывает простую как есть, включая ручную 0 %, а ноль в простой
// колонке — «скидки нет». Исключение — постоянная скидка поставщика (владелец
// значения permanent): ручной ноль её не перекрывает (решение владельца 22.12.2026).
func TestEffectiveDiscount(t *testing.T) {
	mv := func(v int16) *int16 { return &v }

	tests := []struct {
		name          string
		manual, plain *int16
		owner         string
		want          *int16
	}{
		{"ручная перекрывает простую", mv(15), mv(20), "", mv(15)},
		{"ручная 0 — это скидка 0 %, а не «нет скидки»", mv(0), mv(20), "", mv(0)},
		{"без ручной берём простую", nil, mv(20), "", mv(20)},
		{"ноль в простой — скидки нет", nil, mv(0), "", nil},
		{"обе пустые — скидки нет", nil, nil, "", nil},
		{"ручной 0 не перекрывает постоянную", mv(0), mv(5), stock.DiscountOwnerPermanent, mv(5)},
		{"ручной 0 при постоянной без значения — скидки нет", mv(0), nil, stock.DiscountOwnerPermanent, nil},
		{"ручной 0 при чужом владельце — 0 %", mv(0), mv(5), stock.DiscountOwnerExpiry, mv(0)},
		{"ручная 15 важнее постоянной", mv(15), mv(5), stock.DiscountOwnerPermanent, mv(15)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := effectiveDiscount(tc.manual, tc.plain, tc.owner)
			switch {
			case tc.want == nil && got != nil:
				t.Errorf("получено %d, want nil (скидки нет)", *got)
			case tc.want != nil && (got == nil || *got != *tc.want):
				t.Errorf("получено %v, want %d", got, *tc.want)
			default:
				// Значения совпали — проверять нечего.
			}
		})
	}
}

// TestGeneralDiscountOfLots — скидка сайта позиции: максимум effective-значения
// по лотам; лоты без скидки в максимум не попадают, позиция без скидок — nil.
func TestGeneralDiscountOfLots(t *testing.T) {
	mv := func(v int16) *int16 { return &v }

	tests := []struct {
		name string
		lots []stock.Lot
		want *int16
	}{
		{
			name: "берём максимум по лотам",
			lots: []stock.Lot{{GeneralManual: mv(20)}, {General: mv(5)}, {General: mv(0)}},
			want: mv(20),
		},
		{
			name: "ручная 0 перекрывает простую 20 — максимум 0",
			lots: []stock.Lot{{GeneralManual: mv(0), General: mv(20)}},
			want: mv(0),
		},
		{
			name: "скидок нет ни у одного лота",
			lots: []stock.Lot{{}, {General: mv(0)}},
			want: nil,
		},
		{
			name: "лотов нет",
			lots: nil,
			want: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := generalDiscountOfLots(tc.lots)
			switch {
			case tc.want == nil && got != nil:
				t.Errorf("получено %d, want nil (скидки нет)", *got)
			case tc.want != nil && (got == nil || *got != *tc.want):
				t.Errorf("получено %v, want %d", got, *tc.want)
			default:
				// Значения совпали — проверять нечего.
			}
		})
	}
}
