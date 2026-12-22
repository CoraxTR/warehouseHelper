// Пакет usecase — сценарии модуля «Сроки»: кэш остатков (прогрев при старте),
// чтение снапшота для страниц, запись ручных скидок из UI, замена остатков
// по сканам («Обновить сроки»).
//
// Модуль — единственный владелец product_stock: все записи идут через него
// по цепочке «БД → кэш → публикация события». Приёмка и подбор будут ходить
// сюда же (AcceptStock/PickStock — адаптеры появятся вместе с их модулями,
// см. план ~/.hermes/plans/stock-module.md).
package usecase

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"warehouseHelper/internal/innercode"
	"warehouseHelper/internal/metrics"
	"warehouseHelper/internal/sitecheck"
	"warehouseHelper/internal/stock"
)

const trackPkg = "stock"

// Repository — контракт хранилища остатков, реализуется postgres-репозиторием.
type Repository interface {
	// LoadAllStock возвращает все товары каталога с их лотами остатков,
	// отсортированные по (group_name, name, best_before). Товары без остатков
	// приходят с пустым Lots — страницы «Сроки» показывают весь ассортимент,
	// клетки заполняются по мере прихода партий.
	LoadAllStock(ctx context.Context) ([]stock.Product, error)
	// SetManualDiscount обновляет ручные скидки лота по PK; строки нет — stock.ErrLotNotFound.
	SetManualDiscount(ctx context.Context, productID string, bestBefore time.Time, generalManual, telegramManual *int16) error
	// SetDiscounts обновляет «просто»-скидки лотов в одной транзакции (только
	// plain-колонки, ручные не трогаются); строки нет — stock.ErrLotNotFound.
	SetDiscounts(ctx context.Context, writes []stock.DiscountWrite) error
	// LoadProductsByCodes возвращает товары каталога по internal_code
	// (включая товары без остатков) — карта code → товар.
	LoadProductsByCodes(ctx context.Context, codes []string) (map[string]stock.Product, error)
	// LoadProductByID возвращает товар каталога по id; строки нет — stock.ErrProductNotFound.
	LoadProductByID(ctx context.Context, productID string) (stock.Product, error)
	// LoadGroupNameByCode возвращает название первой группы с кодом
	// internal_code[1:4]; пустая строка — группы нет.
	LoadGroupNameByCode(ctx context.Context, groupCode string) (string, error)
	// ReplaceStockLots применяет замену остатков товаров в одной транзакции:
	// upsert лотов (qty = целевое, produced_on = COALESCE(существующего, нового),
	// ручные скидки — целевые) и удаление лотов вне сканов.
	ReplaceStockLots(ctx context.Context, writes []stock.ProductWrite) error
	// AcceptStockLots добавляет принятые лоты в одной транзакции: upsert
	// с qty += (существующий срок увеличивается), produced_on — COALESCE.
	AcceptStockLots(ctx context.Context, lots []stock.LotIn) error
	// PickStockLots списывает подобранные единицы в одной транзакции:
	// qty -= n (не ниже 0), лот, списанный до нуля, удаляется; лот без
	// строки в БД пропускается (дефицит считает usecase по кэшу).
	PickStockLots(ctx context.Context, lots []stock.PickLotIn) error
}

// Publisher — получатель событий об изменениях остатков (вебсокет-хаб).
type Publisher interface {
	PublishStockChange(e stock.Event)

	// PublishCatalogSnapshot рассылает клиентам полный снапшот каталога
	// с остатками — после перечитывания кэша (шов goods: выгрузка/правка
	// товаров меняет products; страницы обновляются без рестарта).
	PublishCatalogSnapshot(rows []stock.Product)
}

// DayStateRecorder — наблюдатель состояния товара по дням (модуль daystate):
// вызывается после каждой записи остатков, чтобы пересчитать строку дня
// (наличие, скидки, sold_out). Ошибка наблюдателя операцию стока не роняет.
type DayStateRecorder interface {
	OnStockChanged(ctx context.Context, productID string) error
}

// WarehouseNotifier — уведомления в чат склада (Telegram) о дефицитах
// списания: остаток по сроку закончился раньше подобранных единиц.
type WarehouseNotifier interface {
	NotifyWarehouse(text string) error
}

// LotChangeListener — наблюдатель «лоты товара изменились»: домен остатков не
// знает, кому это нужно (модуль расчёта скидок, страницы), поэтому потребителя
// подключает di.go сеттером после создания юзкейса (образец
// SetCatalogChangeListener у goods). Вызывается после КАЖДОЙ успешной записи
// лотов, по одному разу на товар. nil — шов отключён (тесты). Ошибка слушателя
// операцию стока не роняет — только лог (как у DayStateRecorder): в БД и кэше
// изменения уже приняты, откатывать их из-за наблюдателя нельзя.
//
// grownLots — сроки лотов товара, у которых остаток ВЫРОС (приёмка, возврат
// лота в остатки, «Обновить сроки» вверх), а не только списан подбором: по этому
// признаку расчёт скидок вправе заполнить ПУСТОЕ место ступенью по сроку вне
// КТ-дней — и только у ЭТИХ пар. Подбор остаток списывает, и ступень за ним не
// идёт (решение владельца 30.09.2026: кладовщик, подобравший заказ, не должен
// ставить скидку на сайте). Пустой список — роста не было: приёмка дальнего
// срока не даёт права на ступень ближнему лоту, которого она не касалась
// (решение владельца 05.10.2026: приняли лот 25.10, а скидка легла на 12.10).
type LotChangeListener interface {
	OnLotsChanged(ctx context.Context, productID string, grownLots []time.Time) error
}

// ManualDiscountListener — необязательный шов того же наблюдателя: ручную скидку
// пары поставили вручную. Такому слушателю нужно пересчитать пару СРАЗУ, не
// дожидаясь минутного тика: окно «Скидок» и правая колонка «Сроков» показывают
// её немедленно, потому что менеджер ставит скидку уже после составления списка
// рассылки (решение владельца 29.09.2026). Слушатель, его не реализующий,
// догоняется минутным тиком.
type ManualDiscountListener interface {
	OnManualDiscountChanged(ctx context.Context, productID string) error
}

// maxDiscount — верхняя граница скидки в процентах (CHECK в БД дублирует).
const maxDiscount = 100

// StockUseCase — кэш остатков + сценарии записи. Кэш — read-модель:
// единственный писатель — сам usecase (репо → кэш → publish).
type StockUseCase struct {
	repo     Repository
	pub      Publisher
	dayState DayStateRecorder
	notifier WarehouseNotifier

	// now — часы юзкейса (подменяются в тестах): ежедневная уборка пар под
	// заморозку решает по ЛОКАЛЬНОЙ дате склада, а не по UTC процесса.
	now func() time.Time

	// lotListener — шов «лоты товара изменились» (модуль расчёта скидок).
	// Ставится сеттером при сборке (di.go) до первой записи, дальше только
	// читается — как dayState/notifier, без мутекса.
	lotListener LotChangeListener

	mu     sync.RWMutex
	cache  map[string]*stock.Product // product_id → товар каталога (Lots — по возрастанию best_before, может быть пустым)
	byCode map[string]string         // internal_code → product_id (шов для будущей приёмки)

	// pendingFreeze — сообщения складу «позиции убраны из сроков», которые
	// Telegram ещё не принял: ретрай на каждом минутном тике. Теряется при
	// рестарте (сообщение — уведомление, а не данные; лоты уже удалены).
	pendingFreeze []string
	// lastFreezeDay — дата последней уборки под заморозку в этом процессе
	// (маркер «один проход в сутки»). Только в памяти: повторный проход после
	// рестарта идемпотентен — удалённых пар в кэше уже нет.
	lastFreezeDay time.Time
}

// NewStockUseCase создаёт сценарий с хранилищем и публикатором (хаб может
// быть nil); dayState — наблюдатель состояния по дням, notifier — уведомления
// в чат склада (оба могут быть nil — тесты/выключенные каналы).
func NewStockUseCase(repo Repository, pub Publisher, dayState DayStateRecorder, notifier WarehouseNotifier) *StockUseCase {
	return &StockUseCase{repo: repo, pub: pub, dayState: dayState, notifier: notifier, now: time.Now}
}

// notifyDayState уведомляет daystate об изменении остатков товаров (без
// дубликатов). Наблюдатель: ошибка только логируется, операция стока не
// роняется — строка дня пересчитается при следующем касании товара.
func (uc *StockUseCase) notifyDayState(ctx context.Context, productIDs ...string) {
	if uc.dayState == nil {
		return
	}
	seen := make(map[string]struct{}, len(productIDs))
	for _, pid := range productIDs {
		if pid == "" {
			continue
		}
		if _, ok := seen[pid]; ok {
			continue
		}
		seen[pid] = struct{}{}
		if err := uc.dayState.OnStockChanged(ctx, pid); err != nil {
			slog.Info(fmt.Sprintf("stock: daystate %s: %v", pid, err))
		}
	}
}

// SetLotChangeListener подключает шов «лоты товара изменились» (di.go после
// создания юзкейса; nil — отключён, тесты). Вызывается после успешной записи
// лотов, поэтому ставить его нужно на сборке, а не на ходу.
func (uc *StockUseCase) SetLotChangeListener(l LotChangeListener) {
	uc.lotListener = l
}

// notifyLotGrown — сроки лотов, у которых остаток ВЫРОС (приёмка, возврат лота
// в остатки, «Обновить сроки» вверх), по товарам: расчёт скидок вправе заполнить
// пустое место ступенью по сроку, не дожидаясь КТ-дня, — и только у этих пар.
// grown — сроки по товару; товар вне карты роста не имеет.
func (uc *StockUseCase) notifyLotGrown(ctx context.Context, grown map[string][]time.Time, productIDs ...string) {
	uc.notifyLotEvent(ctx, grown, productIDs...)
}

// notifyLotChange — лоты товара изменились без роста остатка (подбор, смена
// ручной скидки, записи самого расчёта): свежий оборот нужен, ступень по сроку
// на пустое место — нет.
func (uc *StockUseCase) notifyLotChange(ctx context.Context, productIDs ...string) {
	uc.notifyLotEvent(ctx, nil, productIDs...)
}

// notifyLotEvent сообщает слушателю об изменении лотов товара — по разу на
// уникальный productID (порядок первого появления), grown — сроки выросших
// лотов (nil — роста нет, см. LotChangeListener). Ошибка слушателя только
// логируется: БД и кэш уже записаны, ронять из-за наблюдателя операцию нельзя
// (как у notifyDayState).
func (uc *StockUseCase) notifyLotEvent(ctx context.Context, grown map[string][]time.Time, productIDs ...string) {
	l := uc.lotListener
	if l == nil {
		return
	}
	seen := make(map[string]struct{}, len(productIDs))
	for _, pid := range productIDs {
		if pid == "" {
			continue
		}
		if _, ok := seen[pid]; ok {
			continue
		}
		seen[pid] = struct{}{}
		if err := l.OnLotsChanged(ctx, pid, grown[pid]); err != nil {
			slog.Info(fmt.Sprintf("stock: lot listener %s: %v", pid, err))
		}
	}
}

// notifyManualDiscount — ручную скидку поставили вручную (см.
// ManualDiscountListener): событие уходит только тем слушателям, кто умеет
// пересчитать пару немедленно. Ошибка только логируется — запись уже принята.
func (uc *StockUseCase) notifyManualDiscount(ctx context.Context, productID string) {
	l := uc.lotListener
	if l == nil || productID == "" {
		return
	}
	mn, ok := l.(ManualDiscountListener)
	if !ok {
		return
	}
	if err := mn.OnManualDiscountChanged(ctx, productID); err != nil {
		slog.Info(fmt.Sprintf("stock: manual discount listener %s: %v", productID, err))
	}
}

// WarmUp прогревает кэш всем каталогом с лотами остатков при включении
// программы (товары без остатков — пустой Lots: страницы показывают весь
// ассортимент, а не только позиции в наличии).
func (uc *StockUseCase) WarmUp(ctx context.Context) error {
	done := metrics.Track(trackPkg, "WarmUp")
	defer done()
	products, err := uc.repo.LoadAllStock(ctx)
	if err != nil {
		return fmt.Errorf("warm up stock cache: %w", err)
	}

	uc.mu.Lock()
	uc.swapCacheLocked(products)
	uc.mu.Unlock()

	return nil
}

// swapCacheLocked строит кэш и byCode из списка каталога (без лока —
// вызывающий держит mu).
func (uc *StockUseCase) swapCacheLocked(products []stock.Product) {
	cache := make(map[string]*stock.Product, len(products))
	byCode := make(map[string]string, len(products))
	for i := range products {
		p := &products[i]
		if p.InternalCode != "" {
			byCode[p.InternalCode] = p.ID
		}
		cache[p.ID] = p
	}
	uc.cache = cache
	uc.byCode = byCode
}

// ReloadCatalog перечитывает каталог с остатками из БД и рассылает клиентам
// свежий снапшот. Шов goods: выгрузка/правка товаров из МС меняет products,
// а кэш греется только при старте — без перечитывания новые позиции не
// появятся на «Сроках» до перезапуска. Ошибка чтения: кэш остаётся прежним
// (следующая выгрузка повторит), публикации нет.
func (uc *StockUseCase) ReloadCatalog(ctx context.Context) error {
	done := metrics.Track(trackPkg, "ReloadCatalog")
	defer done()
	products, err := uc.repo.LoadAllStock(ctx)
	if err != nil {
		return fmt.Errorf("reload stock catalog: %w", err)
	}

	uc.mu.Lock()
	uc.swapCacheLocked(products)
	uc.mu.Unlock()

	// Открытым страницам — полный снапшот (клиент умеет applySnapshot).
	if uc.pub != nil {
		uc.pub.PublishCatalogSnapshot(uc.Snapshot())
	}
	return nil
}

// Snapshot возвращает копию всего каталога с лотами остатков,
// отсортированную по (group_name, name) — клиент рендерит группы и строки
// последовательно. Лоты внутри товара — по возрастанию best_before
// (ближайший срок слева); товар без остатков — строка с пустыми клетками.
func (uc *StockUseCase) Snapshot() []stock.Product {
	done := metrics.Track(trackPkg, "Snapshot")
	defer done()
	uc.mu.RLock()
	out := make([]stock.Product, 0, len(uc.cache))
	for _, p := range uc.cache {
		cp := *p
		cp.Lots = append([]stock.Lot(nil), p.Lots...)
		out = append(out, cp)
	}
	uc.mu.RUnlock()

	slices.SortFunc(out, func(a, b stock.Product) int {
		g := strings.ToLower(a.GroupName)
		h := strings.ToLower(b.GroupName)
		if g != h {
			return cmp.Compare(g, h)
		}
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})

	return out
}

// SiteCheckPositions — состояние позиций для модуля «Проверка сайта»: остаток по
// факту (есть ли лот с остатком) и скидка сайта позиции. Реализует шов
// sitecheck.Stock, связка в di.go.
//
// Скидка сайта позиции — максимум эффективного значения канала general по лотам:
// на сайте у позиции одно значение скидки, а не по сроку. Товары без лотов в срез
// не попадают: у них ни остатка, ни скидки (вызывающий читает это как нулевое
// состояние).
func (uc *StockUseCase) SiteCheckPositions(_ context.Context) ([]sitecheck.Position, error) {
	done := metrics.Track(trackPkg, "SiteCheckPositions")
	defer done()

	products := uc.Snapshot()
	out := make([]sitecheck.Position, 0, len(products))
	for _, p := range products {
		if len(p.Lots) == 0 {
			continue
		}
		out = append(out, sitecheck.Position{
			ProductID: p.ID,
			InStock:   inStockLots(p.Lots),
			Discount:  generalDiscountOfLots(p.Lots),
		})
	}

	return out, nil
}

// inStockLots — есть ли хоть один лот с остатком (то же правило, что в
// состояниях по дням: daystate.InStockFromLots).
func inStockLots(lots []stock.Lot) bool {
	for _, l := range lots {
		if l.Qty > 0 {
			return true
		}
	}

	return false
}

// generalDiscountOfLots — скидка сайта позиции: максимум эффективного значения
// канала general по лотам, как скидка дня в состояниях по дням
// (daystate.DiscountFromLots). Эффективное значение пары считает effectiveDiscount
// ниже — это правило НАШИХ колонок product_stock (см. AGENTS.md модуля), у
// daystate и в SQL daystate_repo.go лежат его зеркала. Ни у одного лота скидки
// нет — nil.
func generalDiscountOfLots(lots []stock.Lot) *int16 {
	var top *int16
	for _, l := range lots {
		v := effectiveDiscount(l.GeneralManual, l.General, l.GeneralOwner)
		if v == nil {
			continue
		}
		if top == nil || *v > *top {
			val := *v
			top = &val
		}
	}

	return top
}

// effectiveDiscount — effective-скидка канала из пары колонок product_stock:
// ручная перекрывает «простую» как есть, включая ручную 0 % («скидка 0 %»), а
// ноль в простой колонке — «скидки нет» (NULL). Исключение — постоянная скидка
// поставщика (владелец значения permanent): ручной ноль — запрет движка, а не
// отказ от скидки поставщика, поэтому такое значение он не перекрывает (решение
// владельца 22.12.2026). Держим копию у себя, а не импортируем daystate:
// правило описывает наши колонки, и ради четырёх строк в зависимостях стока не
// должен появляться модуль-сосед — границу сток держит портами (см.
// DayStateRecorder рядом).
func effectiveDiscount(manual, plain *int16, owner string) *int16 {
	if manual != nil {
		if *manual == 0 && owner == stock.DiscountOwnerPermanent {
			return plainPositive(plain)
		}
		return manual
	}
	if plain == nil || *plain == 0 {
		return nil
	}

	return plain
}

// plainPositive — значение «простой» колонки, если оно задано и больше нуля
// (ноль там — legacy-«скидки нет»).
func plainPositive(plain *int16) *int16 {
	if plain == nil || *plain == 0 {
		return nil
	}

	return plain
}

// SetManualDiscount записывает ручные скидки лота из UI (попап по количеству).
// generalManual/telegramManual: 0..100; nil — сброс (NULL). Значения копируются
// в кэш, событие публикуется в хаб.
func (uc *StockUseCase) SetManualDiscount(ctx context.Context, productID string, bestBefore time.Time, generalManual, telegramManual *int16) error {
	done := metrics.Track(trackPkg, "SetManualDiscount")
	defer done()
	if err := validateManualDiscount("скидка сайта", generalManual); err != nil {
		return err
	}
	if err := validateManualDiscount("скидка ТГ", telegramManual); err != nil {
		return err
	}

	uc.mu.RLock()
	p, ok := uc.cache[productID]
	if !ok {
		uc.mu.RUnlock()
		return stock.ErrProductNotFound
	}
	lot := findLot(p, bestBefore)
	uc.mu.RUnlock()
	if lot == nil {
		return stock.ErrLotNotFound
	}

	if err := uc.repo.SetManualDiscount(ctx, productID, bestBefore, generalManual, telegramManual); err != nil {
		return err
	}

	uc.mu.Lock()
	p, ok = uc.cache[productID] // перечитываем под записью — кэш мог смениться
	if !ok {
		uc.mu.Unlock()
		return stock.ErrProductNotFound
	}
	lot = findLot(p, bestBefore)
	if lot == nil {
		uc.mu.Unlock()
		return stock.ErrLotNotFound
	}
	lot.GeneralManual = cloneInt16(generalManual)
	lot.TelegramManual = cloneInt16(telegramManual)
	uc.mu.Unlock()

	if uc.pub != nil {
		uc.pub.PublishStockChange(stock.Event{Kind: stock.EventLotUpsert, ProductID: productID, Lot: lot})
	}
	uc.notifyDayState(ctx, productID)
	uc.notifyLotChange(ctx, productID)
	uc.notifyManualDiscount(ctx, productID)

	return nil
}

// ValidLengths возвращает допустимые длины внутренних штрих-кодов — правила
// разбирателя для клиентского фильтра страницы сканирования (без дублирования
// формата в JS; значение приходит от владельца формата).
func (uc *StockUseCase) ValidLengths() []int {
	return innercode.ValidLengths()
}

// PageContext — контекст страницы «Обновить сроки»: ограничение сканов,
// баннер и ожидаемый код.
type PageContext struct {
	ProductID string // ограничение по товару (пусто — нет)
	GroupCode string // ограничение по группе (пусто — нет)
	Name      string // отображаемое имя (баннер)
	Code      string // ожидаемый internal_code (для ограничения по товару)
}

// UpdatePageContext собирает контекст страницы «Обновить сроки» по параметрам
// перехода: product_id — ограничение по товару (ожидаемый internal_code
// резолвится из каталога), group — ограничение по коду группы (3 цифры).
// Без параметров — полное обновление без ограничений.
func (uc *StockUseCase) UpdatePageContext(ctx context.Context, productID, groupCode string) (PageContext, error) {
	done := metrics.Track(trackPkg, "UpdatePageContext")
	defer done()
	pc := PageContext{}
	switch {
	case productID != "":
		p, err := uc.repo.LoadProductByID(ctx, productID)
		if err != nil {
			return PageContext{}, err
		}
		if p.InternalCode == "" {
			return PageContext{}, fmt.Errorf("у товара %q нет внутреннего кода", p.Name)
		}
		pc.ProductID, pc.Name, pc.Code = p.ID, p.Name, p.InternalCode
	case groupCode != "":
		name, err := uc.repo.LoadGroupNameByCode(ctx, groupCode)
		if err != nil {
			return PageContext{}, err
		}
		pc.GroupCode = groupCode
		pc.Name = name
	default:
		// Полное обновление — без ограничений и ожидаемого кода.
	}
	return pc, nil
}

// ReplaceRequest — замена остатков по сканам «Обновить сроки».
// Scans — сырые штрих-коды; ExpectedProductID/ExpectedGroupCode — ограничения
// страницы (пусто = нет ограничения, полное обновление).
type ReplaceRequest struct {
	Scans             []string
	ExpectedProductID string
	ExpectedGroupCode string
}

// ReplaceStock заменяет остатки сканированных товаров ровно по сканам:
// лоты из сканов апсертятся (qty = сумма сканов по лоту), лоты, которых нет
// в сканах, удаляются. Ручные скидки сохраняются у неистёкших лотов
// (best_before >= сегодня), у истёкших — сбрасываются; «просто»-скидки
// не трогаются. Валидация и запись атомарны: любая ошибка → ничего не меняется.
func (uc *StockUseCase) ReplaceStock(ctx context.Context, req ReplaceRequest) error {
	done := metrics.Track(trackPkg, "ReplaceStock")
	defer done()
	if len(req.Scans) == 0 {
		// Пустой батч — не «нечего делать», а «у товара остатка не нашлось»:
		// оператор обновляет сроки по одному товару и не отсканировал ни одной
		// единицы. Бывает, что на остатке висит 1 шт., а по факту её нет
		// (приёмку забыли отсканировать) — раньше такой товар нельзя было
		// обнулить вовсе (решение владельца 03.11.2026).
		// Только в режиме одного товара: пустой батч по группе обнулил бы весь вид.
		if req.ExpectedProductID == "" {
			return errors.New("нет сканов")
		}

		return uc.zeroStockProduct(ctx, req.ExpectedProductID)
	}

	parsed, err := parseScans(req.Scans, req.ExpectedGroupCode)
	if err != nil {
		return err
	}
	byCode, err := uc.repo.LoadProductsByCodes(ctx, uniqueCodes(parsed))
	if err != nil {
		return fmt.Errorf("load products by codes: %w", err)
	}
	byID := make(map[string]stock.Product, len(byCode))
	for _, p := range byCode {
		byID[p.ID] = p
	}
	batches, order, err := groupScans(parsed, byCode, req.ExpectedProductID)
	if err != nil {
		return err
	}
	plans, err := uc.buildReplacePlans(batches, order)
	if err != nil {
		return err
	}
	return uc.applyReplacePlans(ctx, order, plans, byID)
}

// zeroStockProduct — «остатка нет»: удаляет все лоты товара. Идёт тем же путём,
// что и замена по сканам (репозиторий в одной транзакции → кэш → события →
// день-стейт): скидки уходят вместе с лотами, «Сроки» и сайт видят ноль сразу.
func (uc *StockUseCase) zeroStockProduct(ctx context.Context, productID string) error {
	// Источник — кэш, а не БД: он и есть живое состояние остатков, и лишний
	// поход в базу на каждое обнуление не нужен.
	uc.mu.RLock()
	cached, ok := uc.cache[productID]
	var product stock.Product
	if ok {
		product = *cached
		product.Lots = append([]stock.Lot(nil), cached.Lots...)
	}
	uc.mu.RUnlock()
	if !ok {
		return stock.ErrProductNotFound
	}

	deletes := make([]time.Time, 0, len(product.Lots))
	for _, l := range product.Lots {
		deletes = append(deletes, l.BestBefore)
	}

	plan := replacePlan{inCache: true, deletes: deletes}
	byID := map[string]stock.Product{productID: product}

	return uc.applyReplacePlans(ctx, []string{productID}, []replacePlan{plan}, byID)
}

// ReplaceInventoryLots — замена остатков товаров вида инвентаризации: каждый код
// вида получает лоты ровно по сканам, а код вида без сканов обнуляется (все лоты
// удаляются) — чего на складе не нашли, того нет. Отложка сюда не приходит: её
// единицы уже списаны подбором (решение владельца), и «Обновить сроки»
// (ReplaceStock) их тоже не трогает: отложка — предмет подбора.
//
// Коды — коды склада позиций вида в порядке группы (страница собирает их из
// InventoryProducts, только непустые). Скан с кодом вне вида: код отсутствует в
// карте товаров → groupScans вернёт stock.ErrProductNotFound (страница такой скан
// не пропускает, но домен всё равно проверяет). Валидация и запись атомарны: любая
// ошибка → ничего не меняется. Пустой список кодов → nil (нечего делать).
func (uc *StockUseCase) ReplaceInventoryLots(ctx context.Context, codes, scans []string) error {
	done := metrics.Track(trackPkg, "ReplaceInventoryLots")
	defer done()

	uniqCodes := uniqueTrimmedCodes(codes)
	if len(uniqCodes) == 0 {
		return nil
	}

	var parsed []parsedScan
	if len(scans) > 0 {
		var err error
		parsed, err = parseScans(scans, "")
		if err != nil {
			return err
		}
	}

	// Карта по кодам ВИДА: она же — проверка «скан из вида» в groupScans.
	byCode, err := uc.repo.LoadProductsByCodes(ctx, uniqCodes)
	if err != nil {
		return fmt.Errorf("load products by codes: %w", err)
	}
	byID := make(map[string]stock.Product, len(byCode))
	for _, p := range byCode {
		byID[p.ID] = p
	}

	batches, order, err := groupScans(parsed, byCode, "")
	if err != nil {
		return err
	}
	// Коды вида без сканов — обнуление: пустой батч удалит все существующие лоты
	// товара в deletedLots. Коды вне вида в byCode отсутствуют — им батч не нужен.
	for _, code := range uniqCodes {
		p, ok := byCode[code]
		if !ok {
			continue
		}
		if _, has := batches[p.ID]; has {
			continue
		}
		batches[p.ID] = map[time.Time]*agg{}
		order = append(order, p.ID)
	}

	plans, err := uc.buildReplacePlans(batches, order)
	if err != nil {
		return err
	}
	// Пустой план (ни upsert'ов, ни удалений) — товар не трогаем: без фильтра
	// репозиторий и события (daystate/скидки) дёргались бы по всему виду впустую.
	keptOrder := make([]string, 0, len(order))
	keptPlans := make([]replacePlan, 0, len(plans))
	for i := range plans {
		if len(plans[i].upserts) == 0 && len(plans[i].deletes) == 0 {
			continue
		}
		keptOrder = append(keptOrder, order[i])
		keptPlans = append(keptPlans, plans[i])
	}
	if len(keptPlans) == 0 {
		return nil
	}

	return uc.applyReplacePlans(ctx, keptOrder, keptPlans, byID)
}

// parsedScan — разобранный штрих-код одного скана.
type parsedScan struct {
	code       string
	qty        int64
	producedOn time.Time
	bestBefore time.Time
}

// parseScans разбирает сырые штрих-коды разбирателем и проверяет
// ограничение страницы по группе (3 цифры internal_code[1:4]).
func parseScans(raws []string, expectedGroup string) ([]parsedScan, error) {
	parsed := make([]parsedScan, 0, len(raws))
	for _, raw := range raws {
		raw = strings.TrimSpace(raw)
		c, err := innercode.Parse(raw)
		if err != nil {
			if errors.Is(err, innercode.ErrNotInternal) {
				return nil, stock.ErrScanNotInternal
			}
			return nil, stock.ErrScanInvalid
		}
		if expectedGroup != "" && c.InternalCode[1:4] != expectedGroup {
			return nil, stock.ErrScanGroupMismatch
		}
		parsed = append(parsed, parsedScan{
			code:       c.InternalCode,
			qty:        int64(c.Qty),
			producedOn: c.ProdDate,
			// Нормализация к UTC-полуночи: ключи map time.Time с разными
			// зонами (кэш из БД vs разбор innercode) не совпадают — лоты
			// «теряются», скидки сбрасываются, всё уходит в deletes.
			bestBefore: normalizeDate(c.ExpDate),
		})
	}
	return parsed, nil
}

// uniqueCodes собирает уникальные internal_code в порядке появления.
func uniqueCodes(parsed []parsedScan) []string {
	seen := map[string]struct{}{}
	codes := make([]string, 0, len(parsed))
	for _, s := range parsed {
		if _, ok := seen[s.code]; !ok {
			seen[s.code] = struct{}{}
			codes = append(codes, s.code)
		}
	}
	return codes
}

// uniqueTrimmedCodes собирает непустые коды в порядке появления без дублей:
// пробельные коды вида отбрасываются, дубликат не должен дать два плана.
func uniqueTrimmedCodes(codes []string) []string {
	seen := make(map[string]struct{}, len(codes))
	out := make([]string, 0, len(codes))
	for _, code := range codes {
		code = strings.TrimSpace(code)
		if code == "" {
			continue
		}
		if _, ok := seen[code]; ok {
			continue
		}
		seen[code] = struct{}{}
		out = append(out, code)
	}
	return out
}

// agg — сумма сканов одного лота (товар, срок).
type agg struct {
	qty        int64
	producedOn time.Time
}

// groupScans группирует сканы по (товар, срок) и проверяет ограничение
// страницы по товару. Возвращает батчи по товарам и порядок их появления.
func groupScans(parsed []parsedScan, byCode map[string]stock.Product, expectedProductID string) (batches map[string]map[time.Time]*agg, order []string, err error) {
	batches = map[string]map[time.Time]*agg{}
	for _, s := range parsed {
		p, ok := byCode[s.code]
		if !ok {
			return nil, nil, fmt.Errorf("%w: код %s", stock.ErrProductNotFound, s.code)
		}
		if expectedProductID != "" && p.ID != expectedProductID {
			return nil, nil, stock.ErrScanProductMismatch
		}
		m := batches[p.ID]
		if m == nil {
			m = map[time.Time]*agg{}
			batches[p.ID] = m
			order = append(order, p.ID)
		}
		a := m[s.bestBefore]
		if a == nil {
			a = &agg{}
			m[s.bestBefore] = a
		}
		a.qty += s.qty
		if a.producedOn.IsZero() {
			a.producedOn = s.producedOn
		}
	}
	return batches, order, nil
}

// replacePlan — целевое состояние одного товара после замены.
type replacePlan struct {
	inCache bool
	upserts []stock.Lot      // финальные лоты (кэш + события)
	writes  []stock.LotWrite // целевые значения для репозитория
	deletes []time.Time      // best_before удаляемых лотов
}

// buildReplacePlans вычисляет целевое состояние товаров: ручные скидки
// неистёкших лотов сохраняются, истёкшие сбрасываются; лоты вне сканов
// уходят в deletes. Читает кэш под RLock.
func (uc *StockUseCase) buildReplacePlans(batches map[string]map[time.Time]*agg, order []string) ([]replacePlan, error) {
	today := normalizeDate(time.Now())
	plans := make([]replacePlan, len(order))

	uc.mu.RLock()
	defer uc.mu.RUnlock()
	for i, pid := range order {
		pl := &plans[i]
		cur, ok := uc.cache[pid]
		pl.inCache = ok

		existing := map[time.Time]stock.Lot{}
		if ok {
			for _, l := range cur.Lots {
				existing[normalizeDate(l.BestBefore)] = l
			}
		}
		batch := batches[pid]
		for _, bb := range sortedDates(batch) {
			a := batch[bb]
			var ex *stock.Lot
			if cur, has := existing[bb]; has {
				ex = &cur
			}
			lot, write := targetLot(ex, a, bb, today)
			pl.upserts = append(pl.upserts, lot)
			pl.writes = append(pl.writes, write)
		}
		pl.deletes = deletedLots(existing, batch)
	}
	return plans, nil
}

// targetLot собирает финальный лот и целевое значение для репозитория:
// qty из сканов, produced_on — COALESCE(существующего, нового), ручные
// скидки сохраняются только у лотов со сроком не раньше сегодня.
// ex == nil — лота ещё нет (создаётся с нуля).
//
// Скидки движка (General/Telegram и метка источника) в план НЕ тащим: план
// собирается заранее, а расчёт скидок мог записать значение в промежутке.
// Их берёт mergeLots из ТЕКУЩЕГО кэша при применении (решение владельца
// 14.09: «не тащим, пересчёт на новый час»). В БД ReplaceStockLots эти колонки
// тоже не трогает, так что кэш и БД сходятся.
func targetLot(ex *stock.Lot, a *agg, bb, today time.Time) (lot stock.Lot, write stock.LotWrite) {
	var genMan, tgMan *int16
	if ex != nil && !bb.Before(today) {
		genMan = cloneInt16(ex.GeneralManual)
		tgMan = cloneInt16(ex.TelegramManual)
	}
	produced := a.producedOn
	if ex != nil && ex.ProducedOn != nil {
		produced = *ex.ProducedOn
	}
	lot = stock.Lot{
		BestBefore:     bb,
		Qty:            a.qty,
		ProducedOn:     &produced,
		GeneralManual:  genMan,
		TelegramManual: tgMan,
	}
	write = stock.LotWrite{
		BestBefore:     bb,
		Qty:            a.qty,
		ProducedOn:     a.producedOn,
		GeneralManual:  genMan,
		TelegramManual: tgMan,
	}
	return lot, write
}

// deletedLots — существующие лоты товара, которых нет в батче сканов.
func deletedLots(existing map[time.Time]stock.Lot, batch map[time.Time]*agg) []time.Time {
	var deletes []time.Time
	for bb := range existing {
		if _, in := batch[bb]; !in {
			deletes = append(deletes, bb)
		}
	}
	slices.SortFunc(deletes, func(a, b time.Time) int { return a.Compare(b) })
	return deletes
}

// sortedDates — сроки батча, отсортированные по возрастанию.
func sortedDates(batch map[time.Time]*agg) []time.Time {
	bbs := make([]time.Time, 0, len(batch))
	for bb := range batch {
		bbs = append(bbs, bb)
	}
	slices.SortFunc(bbs, func(a, b time.Time) int { return a.Compare(b) })
	return bbs
}

// applyReplacePlans применяет замену: одна транзакция в БД, затем кэш,
// затем события (сначала удаления, потом upsert'ы — клиент применяет
// к своему состоянию последовательно).
func (uc *StockUseCase) applyReplacePlans(ctx context.Context, order []string, plans []replacePlan, byID map[string]stock.Product) error {
	if err := uc.repo.ReplaceStockLots(ctx, replaceWrites(order, plans)); err != nil {
		return fmt.Errorf("replace stock lots: %w", err)
	}

	uc.mu.Lock()
	if err := uc.applyCacheLocked(order, plans, byID); err != nil {
		uc.mu.Unlock()
		return err
	}
	uc.mu.Unlock()
	uc.publishReplaceEvents(order, plans)
	uc.notifyDayState(ctx, order...)
	// Право на ступень по сроку считаем по КАЖДОЙ паре: сканы «Обновить сроки»
	// могут и прибавить (свежая приёмка), и убрать (пересчёт вниз), поэтому
	// признак — по росту остатка пары, а не по операции.
	for i, pid := range order {
		grown := replaceGrownLots(plans[i], byID[pid])
		if len(grown) == 0 {
			uc.notifyLotChange(ctx, pid)
			continue
		}
		uc.notifyLotGrown(ctx, map[string][]time.Time{pid: grown}, pid)
	}

	return nil
}

// replaceGrownLots — сроки лотов, остаток которых вырос после замены (сумма по
// каждому сроку до и после). Товара не было в кэше — считаем рост по всем
// непустым лотам плана: им неоткуда взяться, кроме приёмки.
func replaceGrownLots(plan replacePlan, before stock.Product) []time.Time {
	was := make(map[time.Time]int64, len(before.Lots))
	for _, l := range before.Lots {
		was[normalizeDate(l.BestBefore)] += l.Qty
	}
	var grown []time.Time
	for _, l := range plan.upserts {
		if l.Qty <= 0 {
			continue
		}
		bb := normalizeDate(l.BestBefore)
		if l.Qty > was[bb] {
			grown = append(grown, bb)
		}
	}

	return grown
}

// replaceWrites собирает правки для репозитория.
func replaceWrites(order []string, plans []replacePlan) []stock.ProductWrite {
	writes := make([]stock.ProductWrite, 0, len(plans))
	for i := range plans {
		writes = append(writes, stock.ProductWrite{
			ProductID: order[i],
			Upserts:   plans[i].writes,
			Deletes:   plans[i].deletes,
		})
	}
	return writes
}

// applyCacheLocked применяет замену к кэшу. Вызывается только под mu.Lock.
func (uc *StockUseCase) applyCacheLocked(order []string, plans []replacePlan, byID map[string]stock.Product) error {
	for i := range plans {
		pl := &plans[i]
		pid := order[i]
		cur, ok := uc.cache[pid]
		if !ok {
			cat, ok := byID[pid]
			if !ok {
				return fmt.Errorf("%w: %s", stock.ErrProductNotFound, pid)
			}
			cp := cat
			cur = &cp
			uc.cache[pid] = cur
			if cur.InternalCode != "" {
				uc.byCode[cur.InternalCode] = pid
			}
		}
		cur.Lots = mergeLots(cur.Lots, pl)
	}
	return nil
}

// mergeLots убирает удаляемые лоты и применяет целевые (замена или добавление).
func mergeLots(lots []stock.Lot, pl *replacePlan) []stock.Lot {
	out := lots[:0]
	for _, l := range lots {
		if containsTime(pl.deletes, l.BestBefore) {
			continue
		}
		out = append(out, l)
	}
	for _, lot := range pl.upserts {
		idx := -1
		for j := range out {
			if out[j].BestBefore.Equal(lot.BestBefore) {
				idx = j
				break
			}
		}
		if idx >= 0 {
			// Скидки движка и метку источника берём из ТЕКУЩЕГО кэша: замена
			// остатков их не меняет, а план мог быть собран до записи расчёта
			// (иначе кэш вернул бы устаревшее значение).
			lot.General = out[idx].General
			lot.Telegram = out[idx].Telegram
			lot.DiscountSource = out[idx].DiscountSource
			out[idx] = lot
		} else {
			out = append(out, lot)
		}
	}
	slices.SortFunc(out, func(a, b stock.Lot) int { return a.BestBefore.Compare(b.BestBefore) })
	if out == nil {
		// Пустой результат — пустой МАССИВ, не nil: lots в JSON обязан быть
		// [], клиент итерирует p.lots.length (null — TypeError).
		out = []stock.Lot{}
	}
	return out
}

// publishReplaceEvents рассылает события замены: lot_delete для удалённых
// лотов, lot_upsert для целевых.
func (uc *StockUseCase) publishReplaceEvents(order []string, plans []replacePlan) {
	if uc.pub == nil {
		return
	}
	for i := range plans {
		pid := order[i]
		for _, bb := range plans[i].deletes {
			uc.pub.PublishStockChange(stock.Event{Kind: stock.EventLotDelete, ProductID: pid, BestBefore: bb})
		}
		for j := range plans[i].upserts {
			lot := plans[i].upserts[j]
			uc.pub.PublishStockChange(stock.Event{Kind: stock.EventLotUpsert, ProductID: pid, Lot: &lot})
		}
	}
}

// normalizeDate приводит дату к UTC-полуночи: единое представление DATE
// для ключей map и сравнений, независимо от зоны источника (БД, innercode).
func normalizeDate(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// containsTime проверяет наличие даты в отсортированном списке.
func containsTime(list []time.Time, t time.Time) bool {
	for _, v := range list {
		if v.Equal(t) {
			return true
		}
	}
	return false
}

// findLot ищет лот по сроку годности в товаре (без блокировок — вызывает
// только под удерживаемой блокировкой кэша).
func findLot(p *stock.Product, bestBefore time.Time) *stock.Lot {
	for i := range p.Lots {
		if p.Lots[i].BestBefore.Equal(bestBefore) {
			return &p.Lots[i]
		}
	}

	return nil
}

// validateManualDiscount проверяет значение скидки: nil — сброс (в БД NULL),
// иначе 0..100. Годится и для ручных скидок UI, и для «просто»-скидок модуля
// расчёта — ограничения колонок одинаковые.
func validateManualDiscount(label string, v *int16) error {
	if v == nil {
		return nil
	}
	if *v < 0 || *v > maxDiscount {
		return fmt.Errorf("%s должна быть в диапазоне 0..100", label)
	}

	return nil
}

// cloneInt16 копирует значение указателя (кэш не держит указатели из запросов).
func cloneInt16(v *int16) *int16 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

// AcceptStock — адаптер модуля приёмки: принятые партии ДОБАВЛЯЮТСЯ к
// остаткам (qty += по существующему сроку, новый срок — новая строка),
// produced_on — COALESCE (известная дата не затирается). После записи —
// кэш и события lot_upsert (клиент «Сроков» обновляется в реальном времени).
func (uc *StockUseCase) AcceptStock(ctx context.Context, lots []stock.LotIn) error {
	done := metrics.Track(trackPkg, "AcceptStock")
	defer done()
	if err := validateAcceptLots(lots); err != nil {
		return err
	}

	if err := uc.repo.AcceptStockLots(ctx, lots); err != nil {
		return fmt.Errorf("accept stock lots: %w", err)
	}

	// Товары вне кэша (не было остатков) — подгружаем из каталога до
	// блокировки кэша; ошибка не откатывает запись в БД (как в applyReplacePlans).
	byID, err := uc.loadAcceptCatalog(ctx, lots)
	if err != nil {
		return err
	}

	uc.mu.Lock()
	events, err := uc.applyAcceptCacheLocked(lots, byID)
	uc.mu.Unlock()
	if err != nil {
		return err
	}

	if uc.pub != nil {
		for _, e := range events {
			uc.pub.PublishStockChange(e)
		}
	}
	ids := make([]string, 0, len(lots))
	grown := make(map[string][]time.Time, len(lots))
	for _, l := range lots {
		ids = append(ids, l.ProductID)
		grown[l.ProductID] = append(grown[l.ProductID], normalizeDate(l.BestBefore))
	}
	uc.notifyDayState(ctx, ids...)
	// Приёмка остаток прибавляет: право на ступень по сроку получают ровно
	// принятые пары (принятый лот 25.10 не даёт права на скидку лоту 12.10,
	// которого приёмка не касалась — решение владельца 05.10.2026).
	uc.notifyLotGrown(ctx, grown, ids...)

	return nil
}

// validateAcceptLots проверяет партии приёмки до записи.
func validateAcceptLots(lots []stock.LotIn) error {
	if len(lots) == 0 {
		return errors.New("нет принятых позиций")
	}
	for _, l := range lots {
		if strings.TrimSpace(l.ProductID) == "" {
			return errors.New("не указан товар")
		}
		if l.Qty <= 0 {
			return fmt.Errorf("товар %s: количество должно быть больше нуля", l.ProductID)
		}
		if l.BestBefore.IsZero() {
			return fmt.Errorf("товар %s: не указан срок годности", l.ProductID)
		}
	}
	return nil
}

// loadAcceptCatalog подгружает из каталога товары, которых нет в кэше
// (не было остатков). Вызывается до блокировки кэша.
func (uc *StockUseCase) loadAcceptCatalog(ctx context.Context, lots []stock.LotIn) (map[string]stock.Product, error) {
	uc.mu.RLock()
	var missing []string
	for _, l := range lots {
		if _, ok := uc.cache[l.ProductID]; !ok {
			missing = append(missing, l.ProductID)
		}
	}
	uc.mu.RUnlock()

	byID := make(map[string]stock.Product, len(missing))
	for _, pid := range missing {
		p, err := uc.repo.LoadProductByID(ctx, pid)
		if err != nil {
			return nil, fmt.Errorf("%w: %s", stock.ErrProductNotFound, pid)
		}
		byID[pid] = p
	}
	return byID, nil
}

// applyAcceptCacheLocked применяет приёмку к кэшу и собирает события.
// Вызывается только под mu.Lock.
func (uc *StockUseCase) applyAcceptCacheLocked(lots []stock.LotIn, byID map[string]stock.Product) ([]stock.Event, error) {
	events := make([]stock.Event, 0, len(lots))
	for _, l := range lots {
		cur, ok := uc.cache[l.ProductID]
		if !ok {
			cat, ok := byID[l.ProductID]
			if !ok {
				return nil, fmt.Errorf("%w: %s", stock.ErrProductNotFound, l.ProductID)
			}
			cp := cat
			cur = &cp
			uc.cache[l.ProductID] = cur
			if cur.InternalCode != "" {
				uc.byCode[cur.InternalCode] = l.ProductID
			}
		}

		idx := -1
		for j := range cur.Lots {
			if cur.Lots[j].BestBefore.Equal(l.BestBefore) {
				idx = j
				break
			}
		}
		if idx >= 0 {
			cur.Lots[idx].Qty += l.Qty
			if l.ProducedOn != nil && cur.Lots[idx].ProducedOn == nil {
				cur.Lots[idx].ProducedOn = l.ProducedOn
			}
		} else {
			cur.Lots = append(cur.Lots, stock.Lot{
				BestBefore: l.BestBefore,
				Qty:        l.Qty,
				ProducedOn: l.ProducedOn,
			})
			slices.SortFunc(cur.Lots, func(a, b stock.Lot) int { return a.BestBefore.Compare(b.BestBefore) })
			idx = sort.Search(len(cur.Lots), func(j int) bool { return !cur.Lots[j].BestBefore.Before(l.BestBefore) })
		}
		lot := cur.Lots[idx]
		events = append(events, stock.Event{
			Kind:       stock.EventLotUpsert,
			ProductID:  l.ProductID,
			BestBefore: l.BestBefore,
			Lot:        &lot,
		})
	}
	return events, nil
}

// PickStock — адаптер модуля подбора заказов (msorders): списание подобранных
// единиц по срокам годности. qty вычитается из лота (product_id, best_before),
// остаток не уходит в минус; лот, списанный до нуля, удаляется (событие
// lot_delete). Лот с остатком меньше запрошенного — дефицит: списывается до
// нуля, складу уходит «Необходимо обновить сроки по {group_name}» (одно
// сообщение на группу). Запись синхронна: БД → кэш → события ws.
func (uc *StockUseCase) PickStock(ctx context.Context, lots []stock.PickLotIn) error {
	done := metrics.Track(trackPkg, "PickStock")
	defer done()

	lots, err := normalizePickLots(lots)
	if err != nil {
		return err
	}

	if err := uc.repo.PickStockLots(ctx, lots); err != nil {
		return fmt.Errorf("pick stock lots: %w", err)
	}

	uc.mu.Lock()
	events, deficitGroups := uc.applyPickCacheLocked(lots)
	uc.mu.Unlock()

	if uc.pub != nil {
		for _, e := range events {
			uc.pub.PublishStockChange(e)
		}
	}

	ids := make([]string, 0, len(lots))
	for _, l := range lots {
		ids = append(ids, l.ProductID)
	}
	uc.notifyDayState(ctx, ids...)
	uc.notifyLotChange(ctx, ids...)

	if len(deficitGroups) > 0 && uc.notifier != nil {
		for _, g := range deficitGroups {
			text := "Необходимо обновить сроки по " + g
			if err := uc.notifier.NotifyWarehouse(text); err != nil {
				slog.Info(fmt.Sprintf("stock: notify warehouse %q: %v", text, err))
			}
		}
	}

	return nil
}

// normalizePickLots валидирует списание и нормализует даты к UTC-полуночи
// (питфолл зон — см. stock-update-scan); дубликаты (товар, срок) суммируются.
func normalizePickLots(lots []stock.PickLotIn) ([]stock.PickLotIn, error) {
	if len(lots) == 0 {
		return nil, errors.New("нет списываемых позиций")
	}

	byKey := make(map[string]int, len(lots)) // key → индекс в out
	out := make([]stock.PickLotIn, 0, len(lots))

	for _, l := range lots {
		if strings.TrimSpace(l.ProductID) == "" {
			return nil, errors.New("не указан товар")
		}
		if l.Qty <= 0 {
			return nil, fmt.Errorf("товар %s: количество должно быть больше нуля", l.ProductID)
		}
		if l.BestBefore.IsZero() {
			return nil, fmt.Errorf("товар %s: не указан срок годности", l.ProductID)
		}
		bb := normalizeDate(l.BestBefore)
		key := l.ProductID + "|" + bb.Format(time.DateOnly)
		if idx, ok := byKey[key]; ok {
			out[idx].Qty += l.Qty
			continue
		}
		byKey[key] = len(out)
		out = append(out, stock.PickLotIn{ProductID: l.ProductID, BestBefore: bb, Qty: l.Qty})
	}

	return out, nil
}

// applyPickCacheLocked применяет списание к кэшу и собирает события и группы
// дефицитов. Вызывается только под mu.Lock. Дефицит считается по кэшу —
// зеркалу БД (обе записи идут одним писателем, синхронно).
func (uc *StockUseCase) applyPickCacheLocked(lots []stock.PickLotIn) (events []stock.Event, deficitGroups []string) {
	events = make([]stock.Event, 0, len(lots))
	groupSeen := make(map[string]struct{})

	for _, l := range lots {
		cur, ok := uc.cache[l.ProductID]
		if !ok {
			// товар вне кэша (не в каталоге остатков) — списать нечего; имени
			// группы нет, уведомление по товару пропускаем
			slog.Info(fmt.Sprintf("stock: pick deficit outside cache: %s %s", l.ProductID, l.BestBefore.Format(time.DateOnly)))
			continue
		}

		idx := -1
		for j := range cur.Lots {
			if cur.Lots[j].BestBefore.Equal(l.BestBefore) {
				idx = j
				break
			}
		}
		if idx < 0 {
			addDeficitGroup(cur, &deficitGroups, groupSeen)
			continue
		}

		lot := cur.Lots[idx]
		if l.Qty > lot.Qty {
			addDeficitGroup(cur, &deficitGroups, groupSeen)
		}

		if l.Qty >= lot.Qty {
			// списан до нуля — лот удаляется (событие lot_delete)
			cur.Lots = append(cur.Lots[:idx], cur.Lots[idx+1:]...)
			if len(cur.Lots) == 0 {
				cur.Lots = []stock.Lot{} // клиент итерирует — не null
			}
			events = append(events, stock.Event{
				Kind:       stock.EventLotDelete,
				ProductID:  l.ProductID,
				BestBefore: lot.BestBefore,
			})
			continue
		}

		cur.Lots[idx].Qty = lot.Qty - l.Qty
		updated := cur.Lots[idx]
		events = append(events, stock.Event{
			Kind:       stock.EventLotUpsert,
			ProductID:  l.ProductID,
			BestBefore: updated.BestBefore,
			Lot:        &updated,
		})
	}

	return events, deficitGroups
}

// addDeficitGroup добавляет группу товара в список групп дефицита (без дублей).
func addDeficitGroup(cur *stock.Product, groups *[]string, seen map[string]struct{}) {
	if cur == nil || strings.TrimSpace(cur.GroupName) == "" {
		return
	}
	if _, ok := seen[cur.GroupName]; ok {
		return
	}
	seen[cur.GroupName] = struct{}{}
	*groups = append(*groups, cur.GroupName)
}

// SetDiscounts записывает «просто»-скидки лотов (шов модуля расчёта скидок):
// General/Telegram идут в discount_general/discount_telegram, метка источника
// (Source) — в discount_source (пустая строка = NULL), ручные скидки UI
// не трогаются. nil — скидка не задана (в БД NULL). Пустой список — нет работы
// (без обращения к БД). Запись синхронна: БД → кэш → события ws; затем
// DayStateRecorder (строки дня) и слушатель лотов (LotChangeListener) — их
// ошибки операцию не роняют.
func (uc *StockUseCase) SetDiscounts(ctx context.Context, writes []stock.DiscountWrite) error {
	done := metrics.Track(trackPkg, "SetDiscounts")
	defer done()

	// Пустой батч — штатная ситуация (пересчёт ничего не меняет): в БД не идём.
	if len(writes) == 0 {
		return nil
	}

	items, err := normalizeDiscountWrites(writes)
	if err != nil {
		return err
	}

	if err := uc.repo.SetDiscounts(ctx, items); err != nil {
		return fmt.Errorf("set discounts: %w", err)
	}

	// Товары вне кэша (не было остатков) — подгружаем из каталога до
	// блокировки кэша; ошибка не откатывает запись в БД (как в loadAcceptCatalog).
	byID, err := uc.loadDiscountCatalog(ctx, items)
	if err != nil {
		return err
	}

	// Запись кэша и события — под одним мутексом: порядок дельт в хабе
	// совпадает с порядком записей кэша (иначе два писателя одного лота
	// доставили бы клиенту устаревшее состояние последним).
	uc.mu.Lock()
	events := uc.applyDiscountsCacheLocked(items, byID)
	if uc.pub != nil {
		for _, e := range events {
			uc.pub.PublishStockChange(e)
		}
	}
	uc.mu.Unlock()

	ids := make([]string, 0, len(items))
	for _, w := range items {
		ids = append(ids, w.ProductID)
	}
	uc.notifyDayState(ctx, ids...)
	uc.notifyLotChange(ctx, ids...)

	return nil
}

// normalizeDiscountWrites валидирует батч скидок и копирует значения: даты —
// к UTC-полуночи (ключ кэша, питфолл зон), указатели — свои копии (кэш и
// репозиторий не держат указатели вызывающего).
func normalizeDiscountWrites(writes []stock.DiscountWrite) ([]stock.DiscountWrite, error) {
	items := make([]stock.DiscountWrite, 0, len(writes))
	for _, w := range writes {
		if strings.TrimSpace(w.ProductID) == "" {
			return nil, errors.New("скидки: не указан товар")
		}
		if w.BestBefore.IsZero() {
			return nil, fmt.Errorf("скидки: товар %s без срока годности", w.ProductID)
		}
		if err := validateManualDiscount("скидка сайта (просто)", w.General); err != nil {
			return nil, err
		}
		if err := validateManualDiscount("скидка ТГ (просто)", w.Telegram); err != nil {
			return nil, err
		}
		source := strings.TrimSpace(w.Source)
		if err := validateDiscountSource(source); err != nil {
			return nil, err
		}
		generalOwner := strings.TrimSpace(w.GeneralOwner)
		if err := validateDiscountOwner("скидка сайта (просто)", generalOwner); err != nil {
			return nil, err
		}
		telegramOwner := strings.TrimSpace(w.TelegramOwner)
		if err := validateDiscountOwner("скидка ТГ (просто)", telegramOwner); err != nil {
			return nil, err
		}
		items = append(items, stock.DiscountWrite{
			ProductID:     w.ProductID,
			BestBefore:    normalizeDate(w.BestBefore),
			General:       cloneInt16(w.General),
			Telegram:      cloneInt16(w.Telegram),
			Source:        source,
			GeneralOwner:  generalOwner,
			TelegramOwner: telegramOwner,
		})
	}

	return items, nil
}

// validateDiscountSource — метка источника: пустая («метки нет») или одна из
// значений, разрешённых CHECK-ом колонки product_stock.discount_source.
// Опечатка движка не должна тихо лечь в БД как чужой источник.
func validateDiscountSource(source string) error {
	switch source {
	case "", stock.DiscountSourceManual, stock.DiscountSourceExpiry, stock.DiscountSourceSurplus,
		stock.DiscountSourcePermanent:
		return nil
	}

	return fmt.Errorf("скидки: неизвестный источник %q", source)
}

// validateDiscountOwner — владелец стоящего значения колонки: пустая строка
// («владельца нет») или одно из значений, разрешённых CHECK-ом колонок
// product_stock.discount_general_owner / discount_telegram_owner. Опечатка
// движка не должна тихо лечь в БД как чужой владелец: от владельца зависит,
// что расчёт снимает.
func validateDiscountOwner(field, owner string) error {
	switch owner {
	case "", stock.DiscountOwnerSurplus, stock.DiscountOwnerExpiry,
		stock.DiscountOwnerEscalation, stock.DiscountOwnerManual, stock.DiscountOwnerPermanent:
		return nil
	}

	return fmt.Errorf("скидки: неизвестный владелец значения (%s) %q", field, owner)
}

// loadDiscountCatalog подгружает из каталога товары, которых нет в кэше
// (не было остатков). Вызывается до блокировки кэша (образец loadAcceptCatalog).
func (uc *StockUseCase) loadDiscountCatalog(ctx context.Context, writes []stock.DiscountWrite) (map[string]stock.Product, error) {
	uc.mu.RLock()
	var missing []string
	seen := make(map[string]struct{}, len(writes))
	for _, w := range writes {
		if _, ok := seen[w.ProductID]; ok {
			continue
		}
		seen[w.ProductID] = struct{}{}
		if _, ok := uc.cache[w.ProductID]; !ok {
			missing = append(missing, w.ProductID)
		}
	}
	uc.mu.RUnlock()

	byID := make(map[string]stock.Product, len(missing))
	for _, pid := range missing {
		p, err := uc.repo.LoadProductByID(ctx, pid)
		if err != nil {
			return nil, fmt.Errorf("%w: %s", stock.ErrProductNotFound, pid)
		}
		byID[pid] = p
	}
	return byID, nil
}

// applyDiscountsCacheLocked применяет «просто»-скидки к кэшу и собирает события
// lot_upsert (nil — скидка снята). Лота в кэше нет — кэш разошёлся с БД: лог,
// событие не публикуем (операцию не роняем — БД уже записана).
// Вызывается только под mu.Lock.
func (uc *StockUseCase) applyDiscountsCacheLocked(writes []stock.DiscountWrite, byID map[string]stock.Product) []stock.Event {
	events := make([]stock.Event, 0, len(writes))
	for _, w := range writes {
		cur, ok := uc.cache[w.ProductID]
		if !ok {
			cat, ok := byID[w.ProductID]
			if !ok {
				slog.Info(fmt.Sprintf("stock: set discounts: товар %s вне кэша и каталога", w.ProductID))
				continue
			}
			cp := cat
			cur = &cp
			uc.cache[w.ProductID] = cur
			if cur.InternalCode != "" {
				uc.byCode[cur.InternalCode] = w.ProductID
			}
		}

		lot := findLot(cur, w.BestBefore)
		if lot == nil {
			slog.Info(fmt.Sprintf("stock: set discounts: лот (%s, %s) вне кэша", w.ProductID, w.BestBefore.Format(time.DateOnly)))
			continue
		}
		lot.General = cloneInt16(w.General)
		lot.Telegram = cloneInt16(w.Telegram)
		// Метка идёт вместе со скидками: пустая строка правки = метки нет
		// (движок снял свою скидку) — кэш обязан совпасть с БД.
		lot.DiscountSource = w.Source
		// Владельцы значений идут тем же правилом: пустая строка правки =
		// владельца нет (движок снял значение) — кэш обязан совпасть с БД.
		lot.GeneralOwner = w.GeneralOwner
		lot.TelegramOwner = w.TelegramOwner

		updated := *lot
		events = append(events, stock.Event{
			Kind:       stock.EventLotUpsert,
			ProductID:  w.ProductID,
			BestBefore: updated.BestBefore,
			Lot:        &updated,
		})
	}

	return events
}
