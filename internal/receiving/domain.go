// Пакет receiving — модуль приёмки.
//
// Владеет таблицей product_supplier_barcodes (связка «внешний код поставщика
// → товар», нужна только приёмке для резолва внешних штрих-кодов). Веса
// принятых единиц передаёт модулю среднего веса (RecordWeights), остатки —
// модулю сроков (AcceptStock): оба шва — интерфейсы на стороне приёмки,
// реализация в корне композиции.
package receiving

import (
	"context"
	"time"
)

// BarcodeRef — связка «внешний код поставщика → товар каталога».
type BarcodeRef struct {
	ExternalCode string `json:"-"` // ключ карты ByExternal, внутри не нужен
	ProductID    string `json:"product_id"`
	ProductName  string `json:"name"`
	InternalCode string `json:"internal_code"`
	Weighted     bool   `json:"weighted"`
}

// ProductRef — товар каталога для кеша приёмки (по internal_code).
type ProductRef struct {
	ProductID    string `json:"product_id"`
	InternalCode string `json:"internal_code"`
	Name         string `json:"name"`
	Weighted     bool   `json:"weighted"`
}

// ProductShelfLife — срок годности товара и признак ряда оборота: нужны отчёту
// приёмки (процент остатка срока и имитация избытка после приёмки).
type ProductShelfLife struct {
	ShelfLife   *int16 // дни; nil — не задан
	TrackWeekly bool   // недельный ряд оборота (7 дн вместо 30)
}

// Cache — кеш приёмки поставщика: правила вычитки, маппинг внешних кодов,
// товары каталога по внутренним кодам, позиции поставщика для ручного выбора.
// Сериализуется целиком на страницу приёмки — JS резолвит сканы локально,
// сервер перевалидирует при сохранении.
type Cache struct {
	ItemRules  []DecodeRule          `json:"item_rules"`
	BoxRules   []DecodeRule          `json:"box_rules"`
	ByExternal map[string]BarcodeRef `json:"by_external"`
	ByCode     map[string]ProductRef `json:"by_code"`
	Products   []ProductRef          `json:"products"`
	// BBByBatch — есть правило (товарное или коробочное), не вычитывающее
	// срок: страница показывает «Срок годности партии», сканы без даты
	// берут его, сканы с датой сверяются с ним (клиентская логика).
	BBByBatch bool `json:"bb_batch"`
	// NoItemCode — у поставщика есть товарное правило без вычитки кода товара
	// (хоть одно; правил нет вовсе — тоже да). Тогда товар для таких сканов
	// задаёт оператор выбором в шапке партии: скан по правилу без кода становится
	// единицей этого товара (вес — из кода, даты сверяются с партией), а скан, чей
	// код известен базе поставщика, в такую партию не принимается.
	NoItemCode bool `json:"no_item_code"`
}

// DecodeRule — распарсенное правило вычитки поставщика (decoderules.Rule
// не экспортируем наружу: пакет decoderules — деталь реализации).
// DateFormat — формат дат правила токеном из decoderules («ддммгг»/«ггммдд»/
// «ддммгггг»); пусто — исторический ДДММГГГГ. Уезжает на страницу приёмки в
// кеше: JS читает даты тем же форматом, что и сервер.
type DecodeRule struct {
	Length     int         `json:"length"`
	DateFormat string      `json:"date_format"`
	Fields     []RuleField `json:"fields"`
}

// Индексы полей в DecodeRule.Fields: у правила товара срок — 3-е поле,
// у правила коробки — 4-е (порядок полей задаёт decoderules).
const (
	ItemBestBeforeField = 3
	BoxBestBeforeField  = 4
)

// RuleField — поле правила: позиция (1-based) и длина; Pos == 0 — поле не задано.
type RuleField struct {
	Pos int `json:"pos"`
	Len int `json:"len"`
}

// ScanKind — тип распознанного скана.
type ScanKind string

const (
	KindItem ScanKind = "item" // единичный товар (кусок)
	KindBox  ScanKind = "box"  // коробка
)

// DecodedScan — результат резолва штрих-кода.
type DecodedScan struct {
	Kind            ScanKind
	Raw             string
	IsInternal      bool // внутренний формат 29/33
	ProductID       string
	InternalCode    string
	ProductName     string
	Weighted        bool   // весовой товар (uom кг/г/т): только ему обязателен вес
	WeightG         *int64 // граммы; nil — не резолвнуто (для весового — обязательно)
	Qty             int64  // кусок = 1, коробка = кол-во вложений (из кода; 0 — не резолвнуто)
	ProducedOn      *time.Time
	BestBefore      *time.Time
	DeclaredQty     *int64 // коробка: заявленное кол-во вложений из кода
	DeclaredWeightG *int64 // коробка: заявленный общий вес из кода
	// Даты, вычитанные КОДОМ коробки (до применения ручных дат партии): по ним
	// Save сверяет даты вложений — код коробки задаёт партию целиком, вложение
	// из другой партии — отказ. nil — поле кода не задано (сверять нечего).
	DeclaredProducedOn *time.Time
	DeclaredBestBefore *time.Time
	// Фактические значения коробки (Σ детей) — заполняет Save:
	ActualQty     int64
	ActualWeightG int64
	Mismatch      bool // факт != заявленное (не блокирует, подсвечивается)
}

// ScanEntry — вход Save: сырой штрих-код + ручные дополнения.
type ScanEntry struct {
	Raw              string      `json:"raw"`
	ManualProductID  string      `json:"manual_product_id"`  // ручной выбор товара (код не резолвнулся)
	ManualWeightG    *int64      `json:"manual_weight_g"`    // ручной вес (не вычитывается из кода)
	ManualProducedOn *time.Time  `json:"manual_produced_on"` // ручная выработка
	ManualBestBefore *time.Time  `json:"manual_best_before"` // ручной срок
	Children         []ScanEntry `json:"children"`           // сканы внутри коробки
}

// SaveRequest — сохранить приёмку поставщика.
type SaveRequest struct {
	SupplierID string      `json:"supplier_id"`
	Scans      []ScanEntry `json:"scans"`
}

// IncomingLot — партия приёмки для имитации избытка: одна строка отчёта даёт
// одну партию (единица приёмки = штука). Тип модуля приёмки, чтобы не тянуть
// пакет скидок в её домен: адаптер к расчёту живёт в сборке (app/di.go).
type IncomingLot struct {
	ProductID   string
	Name        string
	BestBefore  time.Time
	Qty         int64
	ShelfLife   *int16
	TrackWeekly bool
}

// ExcessLot — избыток, который БУДЕТ по паре, если принять приёмку: остаток к
// сроку (с учётом прихода) больше, чем успеет продаться. Считает модуль скидок
// той же формулой, что и скидку по избытку (Q > v × D).
type ExcessLot struct {
	ProductID  string    `json:"product_id"`
	BestBefore time.Time `json:"best_before"`
	CumQty     int64     `json:"cum_qty"`     // накопленный остаток до срока включительно (с приходом)
	PlannedQty int64     `json:"planned_qty"` // сколько успеет продаться до срока (v × D)
	Excess     int64     `json:"excess"`      // избыток: CumQty − v × D (> 0)
}

// SurplusForecaster — расчёт избытка после приёмки; реализуется адаптером над
// модулем скидок (владелец формулы).
type SurplusForecaster interface {
	SurplusAfter(ctx context.Context, now time.Time, incoming []IncomingLot) ([]ExcessLot, error)
}

// SaveResult — результат приёмки: отчёт, куски и коробки (для будущей печати).
type SaveResult struct {
	Rows     []ReportRow `json:"rows"`     // отчёт: товар — срок — принято (кг/шт)
	Units    []Unit      `json:"units"`    // индивидуальные куски
	Boxes    []Box       `json:"boxes"`    // собранные коробки
	Warnings []string    `json:"warnings"` // предупреждения синков среднего веса (не блокируют)
	// Excess — избыток, который возникнет/возник при приёмке этих строк: снимок
	// на момент завершения (до записи остатков). Финал печатает его как есть.
	Excess []ExcessLot `json:"excess"`
}

// ReportRow — строка отчёта приёмки.
type ReportRow struct {
	ProductID   string  `json:"product_id"`
	ProductName string  `json:"name"`
	BestBefore  string  `json:"best_before"` // YYYY-MM-DD
	Weighted    bool    `json:"weighted"`    // весовой: QtyKg в кг; иначе Qty штук
	QtyKg       float64 `json:"qty_kg"`
	Qty         int64   `json:"qty"`
	// ShelfLife — общий срок годности товара (products.shelf_life, дн); nil —
	// срок не задан, и процент остатка срока не считается.
	ShelfLife *int16 `json:"shelf_life"`
	// TrackWeekly — ряд оборота товара (7 дн вместо 30): нужен имитации избытка.
	TrackWeekly bool `json:"track_weekly"`
	// Percent — остаток срока годности, % от общего срока товара на день отчёта;
	// -1 — не считается (срок товара не задан, даты нет). Считает модуль приёмки:
	// правило порогов (75 % / 50 %) — тоже здесь, страница только печатает.
	Percent int `json:"percent"`
	// Level — подсветка строки по остатку срока: "warn" (< 75 %), "crit" (< 50 %),
	// пусто — не подсвечиваем.
	Level string `json:"level"`
}

// Unit — принятый индивидуальный кусок.
type Unit struct {
	ProductID    string     `json:"product_id"`
	InternalCode string     `json:"internal_code"`
	ProductName  string     `json:"name"`
	Weighted     bool       `json:"weighted"` // весовой товар: отчёт в кг, вес идёт в статистику
	WeightG      int64      `json:"weight_g"`
	ProducedOn   *time.Time `json:"produced_on"`
	BestBefore   time.Time  `json:"best_before"`
	InBox        bool       `json:"in_box"`       // лежал в коробке (в подсписке)
	BoxMismatch  bool       `json:"box_mismatch"` // коробка-родитель с расхождением
}

// Box — принятая коробка (для печати): факт по кускам.
type Box struct {
	ProductID       string     `json:"product_id"`
	InternalCode    string     `json:"internal_code"`
	ProductName     string     `json:"name"`
	Weighted        bool       `json:"weighted"` // весовой товар: на наклейку идёт вес, штучному — только вложения
	WeightG         int64      `json:"weight_g"` // Σ весов кусков
	Qty             int64      `json:"qty"`
	ProducedOn      *time.Time `json:"produced_on"`
	BestBefore      *time.Time `json:"best_before"` // nil — срок не вычитывается из кода коробки
	DeclaredQty     *int64     `json:"declared_qty"`
	DeclaredWeightG *int64     `json:"declared_weight_g"`
	Mismatch        bool       `json:"mismatch"`
}

// Ошибки домена.
var (
	ErrScanUnknown = scanError("штрих-код не распознан: нет правила поставщика и это не внутренний формат")
)

type scanError string

func (e scanError) Error() string { return string(e) }
