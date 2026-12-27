// Пакет usecase — отправка подбора в МойСклад (итерация 3). Кнопка
// «Отправить в МС» шлёт только набранные сканы; usecase читает заказ из МС
// ЗАНОВО (заказ + positions + каталог — те же GET, что и для рендера: кэша
// нет, решение владельца 14.09 — PUT обязан собираться из свежих данных),
// пересобирает раздел positions по правилам владельца и PUT-ит заказ сырым
// телом GET (полная замена строк: с id — обновляются, без id — создаются,
// отсутствующие удаляются — проверено на живом API). После 200 OK списывает
// сроки через шов stock (PickStock).
package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"warehouseHelper/internal/metrics"
	"warehouseHelper/internal/msclient/client"
	"warehouseHelper/internal/scanmatch"
	"warehouseHelper/internal/stock"
)

// stubQty — количество строки-заглушки «ожидает единицу» (решение владельца):
// 0.0001 — минимальное количество, которое МС принимает в quantity товара;
// ставится, чтобы дельта в сумме заказа при незамеченной заглушке была
// минимальной. Резерв 0 — строка не «висит» в резервах заказа при закрытии.
const (
	stubQty        = 0.0001
	bbLayout       = "02012006" // ДДММГГГГ (срез кода ЧЗ, клиент не парсит)
	maxScanWeightG = 99999      // 5 знаков веса в коде

	// stateIDReceived — статус МС «Получен»: единственный, из которого подбор,
	// доподбор, замена и переподбор переводят заказ в «Вес подобран» (решение
	// владельца 24.09.2026). Из любого другого статуса PUT уходит БЕЗ смены
	// статуса: возврат заказа в работу не должен затираться (иначе закрытый или
	// переоткрытый заказ терял бы своё состояние).
	stateIDReceived = "8737d601-c0b9-11e3-d6cd-002590a28eca"
)

// Ошибки валидации submit (400 на клиенте).
var (
	ErrSubmitBadRow         = errors.New("битая строка отправки")
	ErrSubmitNoRecords      = errors.New("нет сканов в строке")
	ErrSubmitDuplicateID    = errors.New("позиция передана дважды")
	ErrSubmitRowMissing     = errors.New("позиция не найдена в заказе — обновите страницу")
	ErrSubmitRowUnavailable = errors.New("позиция без кода склада — отправка невозможна")
	ErrSubmitBadBB          = errors.New("неверная дата срока годности (ожидается ДДММГГГГ)")
	ErrSubmitBadWeight      = errors.New("неверный вес в записи скана")
	ErrSubmitOverpick       = errors.New("отсканировано больше единиц, чем в строке заказа")
	// ErrManualEmptyRows — ручное подтверждение без строк.
	ErrManualEmptyRows = errors.New("нет строк для ручного подтверждения")
	// ErrManualBadQty — некорректное ручное значение строки (≤ 0; у штучной —
	// дробное, у весовой — точнее грамма).
	ErrManualBadQty = errors.New("некорректное значение строки (весовая — кг, штучная — целые штуки)")
)

// StockPicker — шов в модуль остатков (stock): списание подобранных единиц
// по срокам годности после успешного обновления заказа в МС. Реализует
// *stock/usecase.StockUseCase через адаптер типов в app/di.go.
type StockPicker interface {
	PickStock(ctx context.Context, lots []stock.PickLotIn) error
}

// StockAcceptor — шов в модуль остатков (stock): приём вернувшихся в сроки
// единиц по срокам этикеток (qty += по (товар, срок)). Пара к StockPicker:
// возврат в сроки при переподборе пишет обратно то, что подбор списал.
// Реализует тот же *stock/usecase.StockUseCase (см. app/di.go).
type StockAcceptor interface {
	AcceptStock(ctx context.Context, lots []stock.LotIn) error
}

// WarehouseNotifier — шов уведомлений в чат склада (Telegram): пересчёт сроков
// по незакрытым строкам при ручном закрытии возврата. Реализует
// *telegram.Notifier (см. app/di.go).
type WarehouseNotifier interface {
	NotifyWarehouse(text string) error
}

// SubmitRequest — набранные сканы страницы заказа: покрыты только строки с
// записями (ненабранные активные строки сервер заглушает сам — B1).
// Пустой Rows — закрытие подбора без единого скана (решение владельца
// 18.11.2026): строки, уже покрытые резервом МС, остаются как есть, остальные
// активные уходят заглушками — ровно то же правило B1.
type SubmitRequest struct {
	Rows []SubmitRow `json:"rows"`
}

// SubmitRow — одна логическая строка отправки: ids — все позиции МС группы
// (первая — «живая», остальные смёрженные — выбывают из заказа), records —
// сканы строки/группы (каждый скан = одна единица товара).
// From — сколько уже набрано на странице ДО этих сканов: у добора (штучная
// строка частично в резерве, 0 < reserve < qty) это резерв строки из МС,
// у обычного подбора и «Переподобрать» — 0. Сервер считает итог строки
// from + сканы и не судит по своему кэшу резерва (клиент сбрасывает резерв
// при переподборе).
type SubmitRow struct {
	IDs     []string     `json:"ids"`
	From    float64      `json:"from"`
	Records []ScanRecord `json:"records"`
}

// ScanRecord — один засчитанный скан: вес в граммах (0 у штучных), дата
// выработки и срок годности ДДММГГГГ (сырые срезы кода ЧЗ, даты клиент не
// парсит). PD пустая — выработку клиент не прислал (старая версия страницы):
// дата выработки считается неизвестной.
type ScanRecord struct {
	WeightG int    `json:"w"`
	PD      string `json:"pd"`
	BB      string `json:"bb"`
}

// SubmitResult — итог отправки. StockWarn заполняется, когда заказ в МС
// обновлён (200), но списание сроков не прошло: повторный submit невозможен
// (заказ уже переведён), остатки списываются вручную. JournalWarn — тот же
// случай для журнала сроков: заказ обновлён, а даты выработки и срока годности
// подобранных единиц не записались, позиции нужно пересчитать вручную.
type SubmitResult struct {
	StockWarn   string `json:"stock_warn,omitempty"`
	JournalWarn string `json:"journal_warn,omitempty"`
}

// submitEntry — сырьё одного заказа, прочитанное на Submit: тело GET заказа
// (эхо для PUT), строки positions как пришли с expand=assortment (порядок
// МС!), типизированные позиции для страницы и каталог по кодам.
type submitEntry struct {
	orderRaw  json.RawMessage
	rowsRaw   []json.RawMessage
	positions []client.MSPosition
	catalog   map[string]CatalogProduct
}

// weightStateFor — статус, который заказ получает при отправке подбора: «Вес
// подобран» ставим ТОЛЬКО из статуса «Получен» (решение владельца 24.09.2026),
// иначе пустая строка — PUT уходит без смены статуса. Пустой id статуса в
// конфиге (смена не настроена) — тоже без смены статуса, как было раньше.
func (uc *UseCase) weightStateFor(order *client.MSOrder) string {
	if uc.weightStateID == "" || order == nil || order.StateID != stateIDReceived {
		return ""
	}
	return uc.weightStateID
}

// notifyPicked — короткая отметка «{номер заказа} +» в общий чат (решение
// владельца 27.12.2026). Уходит ТОЛЬКО после того, как заказ принят МС, и на
// ЛЮБОЙ успешный подбор: даже если сканов не было и все активные строки ушли
// заглушками 0,0001 — плюс всё равно ставится. Ручное подтверждение веса
// (SubmitManual) не плюсуется — это не подбор. Сбой отправки подбор не валит:
// заказ в МС уже обновлён.
func (uc *UseCase) notifyPicked(ctx context.Context, orderName string) {
	if uc.common == nil || orderName == "" {
		return
	}
	if err := uc.common.NotifyCommon(ctx, orderName+" +"); err != nil {
		slog.Error(fmt.Sprintf("msorders: notify common about order %s: %v", orderName, err))
	}
}

// Submit отправляет подбор в МС: читает заказ заново, пересобирает positions
// по набранным сканам, PUT-ит заказ, при 200 — списывает сроки (PickStock).
func (uc *UseCase) Submit(ctx context.Context, id string, req SubmitRequest) (SubmitResult, error) {
	done := metrics.Track(trackPkg, "Submit")
	defer done()

	id = strings.TrimSpace(id)
	if id == "" {
		return SubmitResult{}, ErrEmptyOrderID
	}

	records, err := validateSubmit(req)
	if err != nil {
		return SubmitResult{}, err
	}

	// Свежее чтение: PUT собирается из данных на момент отправки (менеджер
	// мог поменять количества после того, как страница была отрисована).
	order, entry, err := uc.fetchForSubmit(ctx, id)
	if err != nil {
		return SubmitResult{}, err
	}

	out, lots, err := uc.buildSubmitPositions(req, records, entry)
	if err != nil {
		return SubmitResult{}, err
	}

	body, err := buildPutBody(entry.orderRaw, out)
	if err != nil {
		return SubmitResult{}, err
	}

	// Статус «Вес подобран» — только из «Получен» (решение владельца 24.09.2026):
	// заказ в любом другом статусе обновляем без смены статуса.
	if err := uc.ms.UpdateCustomerOrderState(ctx, id, body, uc.weightStateFor(order)); err != nil {
		return SubmitResult{}, fmt.Errorf("update order %s: %w", id, err)
	}

	// Отметка в общий чат — только после того, как МС принял заказ (решение
	// владельца 27.12.2026).
	uc.notifyPicked(ctx, order.Name)

	res := SubmitResult{}
	// Журнал сроков — до шва остатков: даты подобранных единиц не зависят от
	// того, прошло ли списание (заказ в МС уже обновлён).
	res.JournalWarn = uc.writeSubmitJournal(ctx, id, req, records, entry)
	if len(lots) == 0 {
		// Сканов нет (закрытие без подбора) — списывать нечего, шов не дёргаем.
		return res, nil
	}
	if uc.picker == nil {
		// Без шва (не подключён) заказ уже обновлён — остатки не списаны.
		slog.Error(fmt.Sprintf("msorders: stock picker not wired for order %s", id))
		res.StockWarn = "заказ обновлён в МС, но остатки по срокам не списаны — нужен ручной пересчёт сроков"
		return res, nil
	}
	if err := uc.picker.PickStock(ctx, lots); err != nil {
		slog.Error(fmt.Sprintf("msorders: pick stock after order %s updated: %v", id, err))
		res.StockWarn = "заказ обновлён в МС, но остатки по срокам не списаны — нужен ручной пересчёт сроков"
	}

	return res, nil
}

// validateSubmit разбирает и проверяет вход: строки, ids без дублей, записи
// сканов (дата ДДММГГГГ → UTC-полночь, вес 0..99999 г). Пустой набор строк —
// легальный вход «закрыть подбор без сканов» (решение владельца 18.11.2026):
// пассивные строки (резерв > 0 / без кода) остаются как есть, ненабранные
// активные уходят заглушками 0,0001 по общему правилу B1.
func validateSubmit(req SubmitRequest) (map[int][]parsedScan, error) {
	records := make(map[int][]parsedScan, len(req.Rows))
	seen := make(map[string]struct{})
	for i := range req.Rows {
		r := &req.Rows[i]
		if len(r.IDs) == 0 {
			return nil, fmt.Errorf("строка %d: %w", i+1, ErrSubmitBadRow)
		}
		if len(r.Records) == 0 {
			return nil, fmt.Errorf("строка %d: %w", i+1, ErrSubmitNoRecords)
		}
		if r.From < 0 {
			return nil, fmt.Errorf("строка %d: %w: отрицательное набранное %v", i+1, ErrSubmitBadRow, r.From)
		}

		for _, rawID := range r.IDs {
			id := strings.TrimSpace(rawID)
			if id == "" {
				return nil, fmt.Errorf("строка %d: %w", i+1, ErrSubmitBadRow)
			}
			if _, dup := seen[id]; dup {
				return nil, fmt.Errorf("%w: %s", ErrSubmitDuplicateID, id)
			}
			seen[id] = struct{}{}
		}

		parsed := make([]parsedScan, 0, len(r.Records))
		for _, rec := range r.Records {
			bb, err := parseBB(rec.BB)
			if err != nil {
				return nil, fmt.Errorf("строка %d: %w: %q", i+1, ErrSubmitBadBB, rec.BB)
			}
			if rec.WeightG < 0 || rec.WeightG > maxScanWeightG {
				return nil, fmt.Errorf("строка %d: %w: %d", i+1, ErrSubmitBadWeight, rec.WeightG)
			}
			parsed = append(parsed, parsedScan{weightG: rec.WeightG, pd: parsePD(rec.PD), bb: bb})
		}
		records[i] = parsed
	}

	return records, nil
}

// parsedScan — разобранная запись скана: вес в граммах, дата выработки и срок
// годности в UTC-полночь (nil у выработки — не прислали или не разобралась).
type parsedScan struct {
	weightG int
	pd      *time.Time
	bb      time.Time
}

// parseBB разбирает дату срока ДДММГГГГ (срез кода ЧЗ) в UTC-полночь.
func parseBB(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, errors.New("пустая дата")
	}
	t, err := time.Parse(bbLayout, s)
	if err != nil {
		return time.Time{}, err
	}
	return utcDay(t), nil
}

// utcDay приводит время к UTC-полуночи (единый ключ лота остатков).
func utcDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// parsePD разбирает дату выработки ДДММГГГГ (срез кода ЧЗ) в UTC-полночь.
// Пустая строка (старая версия страницы) или неразбираемый срез — nil: дата
// выработки неизвестна. Выработка не участвует ни в сверке строк, ни в
// остатках, поэтому ронять из-за неё подбор нельзя — в этом отличие от срока
// годности (BB: пусто или мусор — 400, ErrSubmitBadBB).
func parsePD(s string) *time.Time {
	t, err := parseBB(s)
	if err != nil {
		return nil
	}

	return &t
}

// coveredRef — разобранная покрытая строка отправки (живая + смёрженные).
type coveredRef struct {
	live      *submitRowMeta
	merged    []*submitRowMeta
	records   []parsedScan
	from      float64 // набрано на странице до сканов (добор: резерв МС)
	productID string
	weighted  bool
}

// submitRowMeta — строка positions из кэша: сырьё в map + разобранные поля.
type submitRowMeta struct {
	idx       int
	m         map[string]any
	id        string
	code      string
	name      string // название товара (assortment.name) — для текстов сверки
	productID string
	weighted  bool
	hasCode   bool
	quantity  float64
	reserve   float64
}

// orderRowMetas разбирает строки positions в метаданные: по одной на строку
// МС (порядок МС сохраняется) и с индексом по id позиции. Общий шаг отправки
// подбора и возврата в сроки.
func orderRowMetas(entry *submitEntry) ([]*submitRowMeta, map[string]*submitRowMeta, error) {
	metas := make([]*submitRowMeta, 0, len(entry.rowsRaw))
	metaByID := make(map[string]*submitRowMeta, len(entry.rowsRaw))
	for i, raw := range entry.rowsRaw {
		m, err := rowMap(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("parse order row %d: %w", i, err)
		}
		meta := metaFromRow(i, m, entry.catalog)
		metas = append(metas, meta)
		if meta.id != "" {
			metaByID[meta.id] = meta
		}
	}

	return metas, metaByID, nil
}

// buildSubmitPositions собирает итоговый список positions (порядок — как в
// кэше/МС) и лоты списания. Правила владельца (итер. 3 + добор): покрытая
// весовая → qty = reserve = from + Σ вес_г / 1000 (from у весовых всегда 0);
// покрытая штучная → qty = reserve = from + число сканов; from > 0 — добор
// строки, частично подобранной ранее (менеджер увеличил количество),
// from == 0 — подбор/переподбор с нуля; недобранный остаток — заглушки
// stubQty (0,0001); ненабранные активные: весовые → 0,0001, штучные →
// разбиение на N заглушек 0,0001; смёрженные хвосты и пассивные строки —
// исключаются/остаются как есть. Лоты списания — только новые сканы
// (базовый резерв строки уже списан ранее).
func (uc *UseCase) buildSubmitPositions(req SubmitRequest, records map[int][]parsedScan, entry *submitEntry) ([]any, []stock.PickLotIn, error) {
	metas, metaByID, err := orderRowMetas(entry)
	if err != nil {
		return nil, nil, err
	}

	// Покрытые: живая строка (ids[0]) + хвосты группы.
	liveByID := make(map[string]*coveredRef, len(req.Rows))
	mergedByID := make(map[string]struct{})
	for i := range req.Rows {
		r := &req.Rows[i]
		live, ok := metaByID[strings.TrimSpace(r.IDs[0])]
		if !ok {
			return nil, nil, fmt.Errorf("%w: %s", ErrSubmitRowMissing, r.IDs[0])
		}
		if !live.hasCode {
			return nil, nil, fmt.Errorf("%w: %s", ErrSubmitRowUnavailable, live.id)
		}
		ref := &coveredRef{
			live:      live,
			records:   records[i],
			from:      r.From,
			productID: live.productID,
			weighted:  live.weighted,
		}
		for _, rawID := range r.IDs[1:] {
			id := strings.TrimSpace(rawID)
			tail, ok := metaByID[id]
			if !ok {
				return nil, nil, fmt.Errorf("%w: %s", ErrSubmitRowMissing, id)
			}
			ref.merged = append(ref.merged, tail)
			mergedByID[id] = struct{}{}
		}
		liveByID[live.id] = ref
	}

	out := make([]any, 0, len(metas))
	var lots []stock.PickLotIn
	for _, meta := range metas {
		if ref, covered := liveByID[meta.id]; covered {
			rows, lot, err := applyCovered(ref)
			if err != nil {
				return nil, nil, err
			}
			out = append(out, rows...)
			if lot != nil {
				lots = append(lots, lot...)
			}
			continue
		}
		if _, merged := mergedByID[meta.id]; merged {
			continue // смёрженный хвост выбывает
		}

		if !meta.hasCode || meta.reserve > 0 {
			// пассивная (без кода) / переподбор — как есть
			out = append(out, entry.rowsRaw[meta.idx])
			continue
		}

		// Ненабранная активная строка — заглушка по типу товара (B1).
		if meta.weighted {
			setQtyReserve(meta.m, stubQty, 0)
			out = append(out, meta.m)
			continue
		}
		out = append(out, stubPieceRow(meta)...)
	}

	return out, lots, nil
}

// applyCovered применяет сканы к живой строке: весовые — суммарный вес,
// штучные — число единиц + составные заглушки на недобор; собирает лоты
// списания (каждый скан = одна единица своего срока).
func applyCovered(ref *coveredRef) ([]any, []stock.PickLotIn, error) {
	if ref.weighted {
		var sum int64
		for _, r := range ref.records {
			sum += int64(r.weightG)
		}
		if sum <= 0 {
			return nil, nil, fmt.Errorf("%w: весовая запись без веса", ErrSubmitBadWeight)
		}
		qty := ref.from + float64(sum)/1000
		setQtyReserve(ref.live.m, qty, qty)
		return []any{ref.live.m}, pickLots(ref), nil
	}

	// Штучная: итог строки = набранное на странице до сканов (from) + новые
	// сканы. from > 0 — добор: менеджер увеличил количество, часть строки
	// уже в резерве МС (списана ранее), доканчиваем до qty; from == 0 —
	// обычный подбор или «Переподобрать» (набираем с нуля). Недобранный
	// остаток — строки-заглушки stubQty («ожидание единицы», reserve 0).
	k := len(ref.records)
	total := ref.live.quantity
	for _, tail := range ref.merged {
		total += tail.quantity
	}
	units := max(1, int(math.Round(total))) // ожидаемых единиц в группе
	picked := int(math.Round(ref.from)) + k
	if picked > units {
		if ref.from > 0 {
			return nil, nil, fmt.Errorf("%w: %s (в резерве %d из %d, отсканировано %d)",
				ErrSubmitOverpick, ref.live.code, int(math.Round(ref.from)), units, k)
		}
		return nil, nil, fmt.Errorf("%w: %s (в строке %d, отсканировано %d)", ErrSubmitOverpick, ref.live.code, units, k)
	}

	setQtyReserve(ref.live.m, float64(picked), float64(picked))
	out := []any{ref.live.m}
	if picked < units {
		for i := 0; i < units-picked; i++ {
			out = append(out, createStub(ref.live.m, stubQty))
		}
	}
	return out, pickLots(ref), nil
}

// stubPieceRow разбивает ненабранную активную штучную строку на N заглушек
// 0,0001: исходная строка становится заглушкой + (N−1) новых без id.
func stubPieceRow(meta *submitRowMeta) []any {
	units := max(1, int(math.Round(meta.quantity)))
	setQtyReserve(meta.m, stubQty, 0)
	out := make([]any, 0, units)
	out = append(out, meta.m)
	for i := 1; i < units; i++ {
		out = append(out, createStub(meta.m, stubQty))
	}
	return out
}

// pickLots собирает списание по записям покрытой строки: каждая запись —
// одна единица товара своего срока (группировка (товар, срок) снаружи не
// нужна: PickStock дедуплицирует сам).
func pickLots(ref *coveredRef) []stock.PickLotIn {
	lots := make([]stock.PickLotIn, 0, len(ref.records))
	for _, r := range ref.records {
		lots = append(lots, stock.PickLotIn{
			ProductID:  ref.productID,
			BestBefore: r.bb,
			Qty:        1,
		})
	}
	return lots
}

// rowMap разбирает сырую строку positions в map (для точечных правок полей).
func rowMap(raw json.RawMessage) (map[string]any, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// metaFromRow достаёт из строки id, код и поля для сборки positions.
func metaFromRow(idx int, m map[string]any, catalog map[string]CatalogProduct) *submitRowMeta {
	meta := &submitRowMeta{idx: idx, m: m}
	meta.id = asString(m["id"])
	if meta.id == "" {
		return meta // строка без id (в кэше так не бывает) — не активна
	}
	meta.quantity = floatField(m["quantity"])
	meta.reserve = floatField(m["reserve"])

	if am, ok := m["assortment"].(map[string]any); ok {
		meta.code = strings.TrimSpace(asString(am["code"]))
		meta.name = strings.TrimSpace(asString(am["name"]))
	}
	if meta.code != "" {
		if p, ok := catalog[meta.code]; ok {
			meta.hasCode = true
			meta.productID = p.ProductID
			meta.weighted = p.Weighted
		}
	}
	return meta
}

// floatField достаёт число из JSON-значения (null/отсутствие → 0).
func floatField(v any) float64 {
	if f, ok := v.(float64); ok {
		return f
	}
	return 0
}

// asString приводит JSON-значение к строке (не-строка → пусто).
func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// setQtyReserve правит quantity/reserve в сырой строке.
func setQtyReserve(m map[string]any, qty, reserve float64) {
	m["quantity"] = qty
	m["reserve"] = reserve
}

// createStub собирает строку для создания (без id/meta/accountId/shipped —
// иначе МС отвечает 412/3013): только поля создания + заглушка количества.
func createStub(base map[string]any, qty float64) map[string]any {
	out := make(map[string]any, 6)
	for _, k := range []string{"assortment", "price", "discount", "vat", "vatEnabled"} {
		if v, ok := base[k]; ok {
			out[k] = v
		}
	}
	setQtyReserve(out, qty, 0)
	return out
}

// buildPutBody собирает тело PUT: полный ответ GET заказа с заменённым
// разделом positions (эхо; служебные поля МС можно не чистить — проверено).
func buildPutBody(orderRaw json.RawMessage, positions []any) (json.RawMessage, error) {
	var body map[string]any
	if err := json.Unmarshal(orderRaw, &body); err != nil {
		return nil, fmt.Errorf("unmarshal order raw: %w", err)
	}
	body["positions"] = positions

	out, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal order body: %w", err)
	}
	return out, nil
}

// ManualRow — строка ручного подтверждения подбора: ids позиции заказа (как в
// SubmitRow: первая — живая строка, остальные — смёрженные хвосты группы) и
// значение, введённое оператором вручную. «Вес» строки = её quantity: у
// весовой это кг, у штучной — штуки.
type ManualRow struct {
	IDs []string `json:"ids"`
	Qty float64  `json:"qty"`
}

// ManualRequest — тело POST /ms/orders/{id}/submit-manual.
type ManualRequest struct {
	Rows []ManualRow `json:"rows"`
}

// manualNoNotifyWarn — предупреждение оператору: заказ в МС обновлён, но складу
// не ушло уведомление о пересчёте остатков (шов telegram не подключён/упал).
const manualNoNotifyWarn = "вес подтверждён вручную, но складу не ушло уведомление о пересчёте остатков — предупредите склад отдельно"

// SubmitManual подтверждает подбор вручную: оператор вводит вес/количество
// строки вместо сканирования кусков (менеджеры просят «общим весом», потом вес
// правят, убрав единицу) — накопительно куски не сканируются. По сохранению в
// МС уходит quantity = reserve = введённое значение и статус «Вес подобран».
// Сроки при этом НЕ списываются: ручной ввод — не подбор кусков, остатки
// расходятся с заказом, поэтому складу уходит уведомление «Необходимо
// пересчитать сроки по позициям…» (как при ручном закрытии возврата).
func (uc *UseCase) SubmitManual(ctx context.Context, id string, req ManualRequest) (SubmitResult, error) {
	done := metrics.Track(trackPkg, "SubmitManual")
	defer done()

	id = strings.TrimSpace(id)
	if id == "" {
		return SubmitResult{}, ErrEmptyOrderID
	}
	if len(req.Rows) == 0 {
		return SubmitResult{}, ErrManualEmptyRows
	}

	// Свежее чтение: PUT собирается из данных на момент подтверждения.
	order, entry, err := uc.fetchForSubmit(ctx, id)
	if err != nil {
		return SubmitResult{}, err
	}

	out, recount, err := buildManualPositions(req, entry)
	if err != nil {
		return SubmitResult{}, err
	}

	body, err := buildPutBody(entry.orderRaw, out)
	if err != nil {
		return SubmitResult{}, err
	}

	// Смена статуса — только из «Получен» (решение владельца 24.09.2026).
	if err := uc.ms.UpdateCustomerOrderState(ctx, id, body, uc.weightStateFor(order)); err != nil {
		return SubmitResult{}, fmt.Errorf("update order %s: %w", id, err)
	}

	// Остатки не трогаем: ручной вес — не подбор кусков (решение владельца).
	res := SubmitResult{}
	// Дат у ручного веса нет: строки журнала по этим позициям убираем, иначе
	// /sroki показывал бы сроки прежнего подбора как актуальные.
	res.JournalWarn = uc.clearJournalPositions(ctx, id, manualRowPositions(req.Rows))
	if uc.notify == nil {
		slog.Error(fmt.Sprintf("msorders: warehouse notifier not wired for order %s", id))
		res.StockWarn = manualNoNotifyWarn

		return res, nil
	}
	if err := uc.notify.NotifyWarehouse(recountText(recount)); err != nil {
		slog.Error(fmt.Sprintf("msorders: notify warehouse about order %s: %v", id, err))
		res.StockWarn = manualNoNotifyWarn
	}

	slog.Info("msorders: подбор подтверждён вручную", "order", id, "rows", len(recount))

	return res, nil
}

// buildManualPositions собирает positions ручного подтверждения: покрытые
// строки получают quantity = reserve = введённое значение, смёрженные хвосты
// группы выбывают (их количество вошло в живую строку — оператор вводит вес
// всей строки), ненабранные активные строки остаются заглушками 0,0001
// (как в обычном подборе), пассивные и строки переподбора — как есть. Лоты
// списания не собираются: ручное подтверждение остатки не трогает. Второе
// значение — позиции для уведомления складу о пересчёте сроков.
func buildManualPositions(req ManualRequest, entry *submitEntry) ([]any, []scanmatch.Expected, error) {
	metas, metaByID, err := orderRowMetas(entry)
	if err != nil {
		return nil, nil, err
	}

	manualByID := make(map[string]float64, len(req.Rows))
	mergedByID := make(map[string]struct{})
	recount := make([]scanmatch.Expected, 0, len(req.Rows))
	for i := range req.Rows {
		r := &req.Rows[i]
		if len(r.IDs) == 0 {
			return nil, nil, fmt.Errorf("строка %d: %w", i+1, ErrSubmitBadRow)
		}
		live, ok := metaByID[strings.TrimSpace(r.IDs[0])]
		if !ok {
			return nil, nil, fmt.Errorf("%w: %s", ErrSubmitRowMissing, r.IDs[0])
		}
		if !live.hasCode {
			return nil, nil, fmt.Errorf("%w: %s", ErrSubmitRowUnavailable, live.id)
		}
		if err := checkManualQty(live, r.Qty); err != nil {
			return nil, nil, err
		}
		for _, rawID := range r.IDs[1:] {
			id := strings.TrimSpace(rawID)
			if _, ok := metaByID[id]; !ok {
				return nil, nil, fmt.Errorf("%w: %s", ErrSubmitRowMissing, id)
			}
			mergedByID[id] = struct{}{}
		}
		manualByID[live.id] = r.Qty
		recount = append(recount, scanmatch.Expected{InternalCode: live.code, Name: live.name})
	}

	out := make([]any, 0, len(metas))
	for _, meta := range metas {
		if qty, covered := manualByID[meta.id]; covered {
			// Ручное значение перекрывает сканы: qty = reserve = введённое.
			setQtyReserve(meta.m, qty, qty)
			out = append(out, meta.m)

			continue
		}
		if _, merged := mergedByID[meta.id]; merged {
			continue // смёрженный хвост выбывает
		}
		if !meta.hasCode || meta.reserve > 0 {
			out = append(out, entry.rowsRaw[meta.idx]) // пассивная / переподбор — как есть

			continue
		}
		// Ненабранная активная строка — заглушка по типу товара (как в Submit).
		if meta.weighted {
			setQtyReserve(meta.m, stubQty, 0)
			out = append(out, meta.m)

			continue
		}
		out = append(out, stubPieceRow(meta)...)
	}

	return out, recount, nil
}

// checkManualQty проверяет введённое значение: больше нуля; у штучной строки —
// целое число штук (дробных штук не бывает), у весовой — кг с точностью до
// грамма (более трёх знаков после запятой — опечатка).
func checkManualQty(meta *submitRowMeta, qty float64) error {
	if qty <= 0 {
		return fmt.Errorf("%w: %s (значение %v)", ErrManualBadQty, meta.code, qty)
	}
	if meta.weighted {
		if math.Abs(qty*1000-math.Round(qty*1000)) > 1e-6 {
			return fmt.Errorf("%w: %s (у весовой — кг, точнее грамма)", ErrManualBadQty, meta.code)
		}

		return nil
	}
	if math.Abs(qty-math.Round(qty)) > 1e-9 {
		return fmt.Errorf("%w: %s (у штучной — целое число штук)", ErrManualBadQty, meta.code)
	}

	return nil
}
