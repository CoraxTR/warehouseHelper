// Пакет discounts — модуль расчёта скидок.
// Считает глубину скидки по сроку годности (лестница от остатка дней) и по
// избытку остатка относительно скорости продаж, сводит кандидатов по каналам
// и отдаёт строки для страницы «Скидки», ТГ-слота и дайджеста.
// Пакет — чистая логика без БД: входы формула получает через тип Input
// (заполняет репозиторий модуля), запись значений идёт через шов стока.
package discounts

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// Отказы Telegram на правку поста чата скидок: Bot API отвечает 400 с текстом,
// отдельного кода у этого класса нет. Классы разведены намеренно —
// «поста нет» лечится новой публикацией, «править нельзя» — правами
// администратора, и повторная публикация там дала бы дубль в канале.
var (
	// ErrShopPostGone — сообщения поста в чате больше нет: удалили руками,
	// снесли модерацией или бот теперь в другом канале (id сменился).
	ErrShopPostGone = errors.New("discounts: пост в чате скидок не найден")
	// ErrShopPostNotEditable — пост есть, но правка отклонена: нет права
	// «Изменение чужих публикаций» или сообщение нередактируемо.
	ErrShopPostNotEditable = errors.New("discounts: пост в чате скидок нельзя править")
)

// Параметры лестницы по сроку годности (согласованы 14.09.2026,
// черновик §4: /root/notes/warehouseHelper-discounts-draft.md).
const (
	twinCoef = 1.49  // a = 7 / 14^0,586 — опора «14 дн → окно 7 дн»
	twinExp  = 0.586 // k = ln(90/7) / ln(1095/14)
	winMax   = 90    // потолок окна, дн (три месяца)

	// Разгон средних и длинных сроков (решение владельца 21.09.2026): 90-дневная
	// позиция должна входить в скидку за 30 дн, а не за 20,81 (по КТ было 17–20).
	rampShelf = 90   // срок, на котором разгон максимален, дн
	rampBase  = 30   // окно на этом сроке, дн
	rampSigma = 0.6  // ширина разгона в ln(Г/rampShelf); σ ≥ 0,6 — иначе окно немонотонно
	shelfCap  = 1095 // три года: здесь окно ровно упирается в потолок

	ktStep    = 2.33 // один пересмотр лестницы, дн
	maxPoints = 5    // максимум точек лестницы
	autoCap   = 50   // потолок автоматической скидки, % (выше — только вручную)
)

// rampAmp — амплитуда разгона: 30 / (1,49 × 90^0,586) − 1 ≈ 0,4417. Подобрана так,
// чтобы на опоре множитель давал ровно 30 дн, а не «около 30».
var rampAmp = float64(rampBase)/(twinCoef*math.Pow(rampShelf, twinExp)) - 1

// Window — окно скидки в днях для срока годности (Г). Одна формула, без ветвлений:
// прежняя кривая плюс плавный разгон с максимумом ровно на опоре 90 дн.
//
//	W = min(1,49 × Г^0,586 × (1 + 0,4417 × exp(−(ln(Г/90)/0,6)²)) ; 90)
//
// Свойства, ради которых форма такая: короткие сроки остаются прежними (до 21 дн
// разгон добавляет меньше 0,01 дн), на опоре ровно 30 дн, излома на опоре нет
// (89 дн → 29,8; 90 дн → 30), окно монотонно растёт по сроку, потолок 90 дн
// по-прежнему включается ровно на трёх годах. Срок не задан (shelfLife <= 0) →
// окна нет (0).
func Window(shelfLife int16) float64 {
	if shelfLife <= 0 {
		return 0
	}
	g := float64(shelfLife)
	ramp := math.Exp(-math.Pow(math.Log(g/rampShelf)/rampSigma, 2))
	return min(twinCoef*math.Pow(g, twinExp)*(1+rampAmp*ramp), float64(winMax))
}

// Points — число точек (ступеней) лестницы внутри окна: clamp(floor(W/2,33), 1, 5).
// Ровно 2,33 дн на один пересмотр, поэтому короткие сроки получают одну точку.
func Points(w float64) int {
	if w <= 0 {
		return 1
	}
	n := int(math.Floor(w/ktStep + 1e-9))
	if n < 1 {
		return 1
	}
	if n > maxPoints {
		return maxPoints
	}
	return n
}

// Step — шаг лестницы в днях: W / N. Без точек (n <= 0) шага нет (0).
func Step(w float64, n int) float64 {
	if w <= 0 || n <= 0 {
		return 0
	}
	return w / float64(n)
}

// winEps — допуск сравнения окна. Константы кривой (1,49 и 0,586) округлены, поэтому
// «ровно 7 дней» у 14-дневной партии приходит как 6,9957. Без допуска она потеряла бы
// седьмой день, а он — опора §4. Допуск много меньше половины дня, так что целых дней
// в окне по-прежнему ровно floor(окна).
const winEps = 0.05

// inWindow — «остаток дней ещё внутри окна». Окно округляется ВНИЗ до целого дня:
// остаток срока всегда целый, дробная часть окна лишнего дня скидки не даёт.
func inWindow(w float64, daysLeft int) bool {
	if w <= 0 {
		return false
	}
	return daysLeft <= int(math.Floor(w+winEps))
}

// asInt16 — приведение int к int16 с проверкой границ. Значения расчёта
// заведомо малы (0..50), но конверсия без проверки не проходит линт (gosec
// G115): проверка границ — его же рекомендованный способ.
func asInt16(v int) int16 {
	if v < math.MinInt16 || v > math.MaxInt16 {
		return 0 // недостижимо: ступени лестницы не выходят из 10..50
	}
	return int16(v)
}

// startPercent — первая (минимальная) ступень лестницы: 50 − 10×(N−1).
// N = 1 → 50, N = 3 → 30, N = 5 → 10.
func startPercent(n int) int16 {
	if n < 1 {
		n = 1
	}
	return asInt16(autoCap - 10*(n-1))
}

// ExpiryPercent — скидка по сроку годности, %.
// Вне окна (D > W), по просроченной партии (D <= 0) и без заданного срока — 0.
// Внутри окна ступени идут от старта вверх по 10 % за точку:
// k = min(floor(D/шаг), N−1), d = max(старт, 50 − 10×k). Потолок автомата — 50.
func ExpiryPercent(shelfLife int16, daysLeft int) int16 {
	w := Window(shelfLife)
	if !inWindow(w, daysLeft) || daysLeft <= 0 {
		return 0
	}
	n := Points(w)
	step := Step(w, n)
	if step <= 0 {
		return startPercent(n)
	}
	k := int(math.Floor(float64(daysLeft)/step + 1e-9))
	k = min(k, n-1)
	d := asInt16(autoCap - 10*k)
	if start := startPercent(n); d < start {
		d = start
	}
	return d
}

// surplusPercent — скидка по избытку, %: всегда 10 (решение владельца).
const surplusPercent = 10

// DailyRate — скорость продаж, шт/день: оборот за период, делённый на дни
// периода (недельный ряд — на 7, месячный — на 30). Период не задан
// (periodDays <= 0) или оборота нет (в т.ч. отрицательный после возвратов
// задним числом) → 0.
func DailyRate(turnover float64, periodDays int) float64 {
	if periodDays <= 0 || turnover <= 0 {
		return 0
	}
	return turnover / float64(periodDays)
}

// SurplusCoeff — во сколько раз накопленного остатка больше, чем успеет
// продаться за оставшийся срок: coef = Q / (v × D), где Q — остаток по паре и
// всем парам с меньшим сроком включительно, v — скорость (DailyRate),
// D — остаток дней. Избыток есть ⇔ coef > 1 (строгое сравнение: «ровно
// столько, сколько продаётся» — ещё не избыток).
// Нет данных об обороте, v <= 0 или D <= 0 → (0, false).
// При coef <= 1 возвращается сам коэф (нужен для отладки/отчёта), ok = false.
// Отдельного признака «данные оборота есть» не нужно: скорость v = 0 бывает
// ровно тогда, когда данных нет, — проверки rate достаточно.
func SurplusCoeff(cumQty int64, rate float64, daysLeft int) (float64, bool) {
	if rate <= 0 || daysLeft <= 0 {
		return 0, false
	}
	coef := float64(cumQty) / (rate * float64(daysLeft))
	return coef, coef > 1
}

// SurplusPercent — скидка по избытку, %: константа 10 (отдельная функция,
// чтобы число не «магичило» в resolve и в текстах отчёта).
func SurplusPercent() int16 { return surplusPercent }

// Source — источник скидки пары (лот, канал). Порядок значений задаёт приоритет
// сведения кандидатов, поэтому SourceNone = 0 — «скидки нет».
type Source int

// Источники скидки по убыванию приоритета.
const (
	SourceNone           Source = iota // скидки нет
	SourceManual                       // ручная скидка менеджера (пишет stock, UI сроков)
	SourceTelegramManual               // ручная скидка ТГ-канала: пара в работе, сайт берёт её подъёмом 16:00
	SourceExpiry                       // лестница по сроку годности
	SourceSurplus                      // избыток остатка к скорости продаж
	SourcePermanent                    // постоянная скидка поставщика (products.permanent_discount, 03.11.2026)
)

// String — короткое имя источника для логов и отчётов.
func (s Source) String() string {
	switch s {
	case SourceNone:
		return "none" // скидки нет: в product_stock это NULL (пустая метка)
	case SourceManual:
		return "manual"
	case SourceTelegramManual:
		return "manual_tg"
	case SourceExpiry:
		return "expiry"
	case SourceSurplus:
		return "surplus"
	case SourcePermanent:
		return ReasonPermanent
	}
	return "none" // недостижимо: все значения Source перечислены выше
}

// Owner — владелец стоящего значения колонки пары (product_stock
// .discount_general_owner / .discount_telegram_owner): кто поставил значение.
// Метка Source отвечает на «почему скидка», Owner — на «кто поставил это
// значение»; расчёт снимает значение по владельцу, а не по числу (решение
// владельца 02.10.2026). Порядок значений роли не играет.
type Owner int

// Владельцы значения.
const (
	OwnerNone       Owner = iota // владельца нет: значения нет либо он не известен
	OwnerSurplus                 // значение поставлено движком по избытку
	OwnerExpiry                  // значение поставлено ступенью по сроку годности
	OwnerEscalation              // значение поставлено ТГ-днём (план 14:00, подъём 16:00)
	OwnerManual                  // значение поставлено человеком (подъём ручной ТГ на сайт)
	OwnerPermanent               // значение поставлено постоянной скидкой поставщика (03.11.2026)
)

// ownerEscalation — значение владельца «ТГ-день». Своей метки причины у него нет
// (метка пишется из причины позиции плана), поэтому литерал живёт здесь один раз.
const ownerEscalation = "escalation"

// String — значение колонки product_stock.discount_*_owner: пустая строка =
// владельца нет (в БД NULL). Имена владельцев «избыток» и «срок» совпадают с
// метками причин (Reason*): это разные вопросы об одном основании — почему скидка
// (метка) и кто поставил стоящее значение (владелец).
func (o Owner) String() string {
	switch o {
	case OwnerNone:
		return ""
	case OwnerSurplus:
		return ReasonSurplus
	case OwnerExpiry:
		return ReasonExpiry
	case OwnerEscalation:
		return ownerEscalation
	case OwnerManual:
		return ReasonManual
	case OwnerPermanent:
		return ReasonPermanent
	}
	return ""
}

// ParseOwner — владелец из значения колонки БД (CHECK в схеме). Неизвестное
// значение читается как OwnerNone («владелец не наш») — такое значение расчёт не
// снимает: молча трактовать чужую метку как свою опаснее, чем оставить как есть.
func ParseOwner(s string) Owner {
	switch s {
	case ReasonSurplus:
		return OwnerSurplus
	case ReasonExpiry:
		return OwnerExpiry
	case ownerEscalation:
		return OwnerEscalation
	case ReasonManual:
		return OwnerManual
	case ReasonPermanent:
		return OwnerPermanent
	}
	return OwnerNone
}

// LotPlan — контроль продаж добора по паре из истории рассылок ТГ-дня: остаток
// пары в момент плана и план продаж по ней (initial_qty/plan_qty позиции
// рассылки). Задан только у добора из избытка — у сроковых позиций плана нет.
type LotPlan struct {
	Initial int64
	Plan    int64
}

// Done — план продаж добора выполнен: остатка осталось не больше, чем
// планировали продать за день (контроль вечернего подъёма, решение владельца
// 24.09.2026). По нему выходит скидка, поставленная ТГ-днём.
func (p LotPlan) Done(qty int64) bool {
	return qty <= p.Initial-p.Plan
}

// SurplusLot — избыток пары для отчёта в чат управления: тот же расчёт, что
// даёт скидку 10 % по избытку (Q/(v×D) > 1), поэтому числа чата и движка
// скидок не расходятся.
//
// CumQty — остаток, накопленный до этого срока включительно (сам лот и все
// лоты с более ранним сроком); PlannedQty — сколько ориентировочно продадим до
// этой даты (скорость в день × остаток дней).
type SurplusLot struct {
	ProductID  string
	Name       string
	BestBefore time.Time
	CumQty     int64
	PlannedQty int64
	// Qty — остаток самой пары (без более ранних сроков).
	Qty   int64
	Coeff float64
	// Expiry — ступень по сроку на сегодня (nil — вне окна). Если она глубже
	// избытка, на сайте стоит именно она: в чате такая пара помечается, чтобы
	// избыток не читался как «ничего не делаем».
	Expiry *int16
	// Site — действующая скидка сайта (победитель Resolve), %; nil — нет.
	Site *int16
	// TG — скидка ТГ-канала: ручная ТГ, иначе значение колонки.
	TG *int16
}

// IncomingLot — партия, которую приёмка собирается принять: вход имитации
// «что будет с избытком, если принять посчитанное». Поля — те же, что нужны
// Evaluate (срок, количество, признак товара), остальное расчёт берёт из своего
// снапшота стока.
type IncomingLot struct {
	ProductID   string
	Name        string
	BestBefore  time.Time
	Qty         int64 // штук (кусков) в партии; весовой товар тоже в штуках
	ShelfLife   *int16
	TrackWeekly bool
}

// SurplusForecast — пара, по которой ПОСЛЕ приёмки будет избыток: остаток к
// сроку больше, чем успеет продаться (v × D). Считает тот же Evaluate, что и
// скидку по избытку, поэтому числа финала приёмки сходятся с движком.
//
// В отличие от SurplusLot здесь считаются ТОЛЬКО пары со своим избытком
// (coef > 1), без расширения на группу: приёмке нужен ответ «сколько лишнего и
// по какой срок», а не «какие лоты получают скидку 10 %».
type SurplusForecast struct {
	ProductID  string
	Name       string
	BestBefore time.Time
	Qty        int64   // остаток пары после приёмки
	CumQty     int64   // накопленный остаток до срока включительно (включая приход)
	PlannedQty int64   // сколько успеет продаться до срока (v × D)
	Excess     int64   // избыток: CumQty − v × D (> 0)
	Coeff      float64 // Q / (v × D), > 1
}

// HasDiscount — на паре стоит скидка хотя бы в одном канале (в таблице такая
// клетка подсвечивается).
func (s SurplusLot) HasDiscount() bool {
	return s.Site != nil || s.TG != nil
}

// DiscountLabel — скидки пары для подписи под сроком: «40%» или «10% · ТГ 20%».
func (s SurplusLot) DiscountLabel() string {
	parts := make([]string, 0, 2)
	if s.Site != nil {
		parts = append(parts, fmt.Sprintf("%d%%", *s.Site))
	}
	if s.TG != nil {
		parts = append(parts, fmt.Sprintf("ТГ %d%%", *s.TG))
	}

	return strings.Join(parts, " · ")
}

// ExpiryWins — скидка сайта уже идёт от лестницы по сроку, а не от избытка.
func (s SurplusLot) ExpiryWins() bool {
	return s.Expiry != nil && *s.Expiry > SurplusPercent()
}

// Candidate — один претендент на скидку пары (лот, канал) от своего источника.
// Percent == nil — источник скидку не дал.
type Candidate struct {
	Source  Source
	Percent *int16
}

// Resolve — победитель среди кандидатов канала по приоритету:
// ручная → максимум из {постоянная, срок годности, избыток}.
//
// Ручная скидка задана (manual != nil) — побеждает как есть, ВКЛЮЧАЯ 0:
// «0 %» — такая же скидка менеджера, как 30 %, и лестницу расчётных скидок она
// блокирует (решение владельца, сентябрь 2026 — инверсия прежнего «0 = NULL»).
// Исключение из «0 побеждает» — постоянная скидка поставщика: ручной ноль это
// запрет движка, а не отказ от скидки поставщика, поэтому постоянная остаётся
// полом канала и на паре с нулём (решение владельца 22.12.2026).
// nil ручной — ручного применения нет, скидку даёт расчётный источник, и только
// при значении > 0. Постоянная скидка поставщика — пол канала сайта (решение
// владельца 03.11.2026): лесенка и избыток могут её только поднять. При
// равенстве побеждает постоянная — поднимать нечего, а место в окне она не
// занимает (см. Row.Permanent). Отрицательное значение ручной — мусор из БД
// (запись валидируется 0..100), скидкой не считается.
// Нет ни одного кандидата → (nil, SourceNone).
func Resolve(manual, permanent, expiry, surplus *int16) (*int16, Source) {
	if manual != nil && *manual >= 0 {
		if *manual == 0 && permanent != nil && *permanent > 0 {
			return permanent, SourcePermanent
		}
		return manual, SourceManual
	}
	// Постоянная идёт первой: при равном проценте побеждает она (порядок
	// кандидатов и решает ничью — «строго больше» ниже).
	cands := []Candidate{
		{Source: SourcePermanent, Percent: permanent},
		{Source: SourceExpiry, Percent: expiry},
		{Source: SourceSurplus, Percent: surplus},
	}
	var best *int16
	var bestSource Source
	for _, c := range cands {
		if c.Percent == nil || *c.Percent <= 0 {
			continue
		}
		if best == nil || *c.Percent > *best {
			best, bestSource = c.Percent, c.Source
		}
	}
	if best == nil {
		return nil, SourceNone
	}
	return best, bestSource
}

// Input — вход матчинга формул: одна пара (товар, срок) вместе с товарными
// признаками и данными оборота. Заполняет репозиторий модуля (Task 6: чтение
// product_stock JOIN products прямым SQL по образцу daystate.LotsSnapshot);
// расчётная логика пакета работает только с этим типом и БД не знает.
type Input struct {
	ProductID   string
	Name        string
	GroupName   string
	ShortList   bool
	TrackWeekly bool
	ShelfLife   *int16 // NULL — срок не задан
	BestBefore  time.Time
	Qty         int64
	PeriodDays  int // дни периода оборота: 7 (недельный ряд) или 30 (месячный)

	// Данные карточки для письма складу (второе сообщение 14:00): цена продажи
	// из МС в копейках (NULL — МС не отдала), единица измерения и адрес позиции
	// на сайте (products.site_url — ручное поле карточки, пусто — не задан).
	// Расчёту они не нужны: скидку считают Qty/ShelfLife/оборот.
	UOM       string
	SalePrice *int64
	SiteURL   string

	// Текущие скидки лота (product_stock): plain — «простые» колонки, их пишет
	// движок расчёта; manual — ручные, их пишет UI сроков. NULL = не задана.
	GeneralPlain   *int16
	GeneralManual  *int16
	TelegramPlain  *int16
	TelegramManual *int16
	// DiscountSource — источник действующего plain-значения general
	// (product_stock.discount_source): "expiry" | "surplus" | "" — не задан.
	// Нужен для подсветки и подписи строки отчёта («почему скидка»).
	DiscountSource string
	// GeneralOwner — владелец стоящего значения колонки сайта
	// (product_stock.discount_general_owner): "surplus" | "expiry" |
	// "escalation" | "" — владельца нет. Отвечает на «кто поставил значение»:
	// снятие работает по владельцу, а не по числу (решение владельца 02.10.2026).
	GeneralOwner string
	// TelegramOwner — владелец стоящего значения ТГ-колонки
	// (product_stock.discount_telegram_owner): её пишет ТГ-день → "escalation".
	TelegramOwner string
	// TelegramPosted — лот есть в ОПУБЛИКОВАННОЙ рассылке сегодняшнего ТГ-дня
	// (discount_telegram_digest.shop_message_id <> 0, пост чата скидок уже
	// отправлен). План 14:00 пишет ТГ-колонку заранее, поэтому значение
	// колонки само по себе «у подписчиков» не значит: до публикации отчёт по
	// факту (AppliedRow) печатает скидку канала сайта (жалоба владельца
	// 01.12.2026: в дайджесте после 14:00 стояли (ТГ) со скидкой, которая ещё
	// только будет).
	TelegramPosted bool

	// Постоянная скидка поставщика (products.permanent_discount /
	// permanent_discount_until, решение владельца 03.11.2026): пол канала сайта
	// на срок до даты включительно. Хранится на ТОВАРЕ и приезжает в каждой паре
	// товара, а действует ли она — решает PermanentActive.
	Permanent      *int16
	PermanentUntil *time.Time
}

// mskZone — день решений владельца считается по Москве: сервер живёт в UTC, а
// «действует до 05.11» человек понимает как московские сутки (03.11.2026).
var mskZone = time.FixedZone("МСК", 3*60*60)

// PermanentActive — действующая постоянная скидка товара на день расчёта:
// процент задан и дата окончания ещё не прошла (день включительно, по Москве).
// Сравниваем календарные дни, а не моменты: DATE приезжает как полночь UTC, и
// сравнение моментов сдвинуло бы границу на сутки.
func (in Input) PermanentActive(day time.Time) *int16 {
	if in.Permanent == nil || *in.Permanent <= 0 || in.PermanentUntil == nil {
		return nil
	}
	if in.PermanentUntil.Format(time.DateOnly) < day.In(mskZone).Format(time.DateOnly) {
		return nil
	}

	return in.Permanent
}
