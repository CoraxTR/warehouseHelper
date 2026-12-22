// Состояние пар (лот + канал сайта) на момент расчёта: общий шаг тика избытка,
// утреннего пересчёта по сроку и реестра — чтобы «что считается» было в одном
// месте, а не расползалось по recalc и registry.
package usecase

import (
	"slices"
	"time"

	"warehouseHelper/internal/discounts"
)

// Дни периода оборота: недельный ряд — неделя, месячный — месяц
// (решение владельца 14.09.2026, черновик §12).
const (
	weekDays  = 7
	monthDays = 30
)

// PairState — состояние одной пары (лот + канал сайта) на момент расчёта:
// что даёт каждый источник скидки и что стоит в product_stock сейчас.
type PairState struct {
	Key        discounts.LotKey
	ProductID  string
	Name       string
	GroupName  string
	ShortList  bool
	BestBefore time.Time
	DaysLeft   int    // best_before − today; последний день (0) — вне расчёта
	ShelfLife  *int16 // NULL — срок годности не задан
	Qty        int64  // остаток лота

	// Данные карточки (из Input): нужны письму складу — цена, единица измерения
	// и адрес позиции на сайте. Расчёту не нужны.
	UOM       string
	SalePrice *int64
	SiteURL   string

	// Накопленный остаток: Q пары плюс все пары товара с меньшим сроком
	// (передние по FIFO), включая саму пару.
	CumQty int64

	// Действующий средний оборот: Turnover — за период (шт), Rate — в день.
	Turnover   float64
	PeriodDays int
	Rate       float64
	HasRate    bool // есть ли данные о продажах (нет данных → избытка нет)

	// Кандидаты по каналам: nil — источник скидку не даёт.
	Manual     *int16  // ручная скидка канала сайта: nil — ручного нет, значение (в т.ч. 0 — «скидка 0 %», пара заморожена) применяется
	Expiry     *int16  // лестница по сроку на сегодня (>0), вне окна — nil
	Surplus    *int16  // 10 при избытке, nil — избытка нет
	Coeff      float64 // коэффициент избытка Q/(v×D), >1 — избыток
	HasSurplus bool
	// Permanent — действующая постоянная скидка товара (пол канала сайта,
	// решение владельца 03.11.2026): nil — её нет или дата окончания вышла.
	// Место в окне она не занимает (см. discounts.Row.Permanent).
	Permanent *int16
	// SurplusGroup — пара входит в группу избытка товара: избыток есть у неё
	// самой или у любого более далёкого срока, и скидка 10 % ложится на все
	// сроки группы (опора A, решение владельца 23.09.2026). Ставит Evaluate.
	SurplusGroup bool

	// BlockedByGeneralZero — пара накрыта запретом менеджера на СКИДКУ: у товара
	// есть пара с ручным нулём в колонке сайта, и её срок не позже этой. Запрет
	// каскадный: «0 блокирует все сроки дальше того, на который поставлен»
	// (решение владельца, 15.09.2026), поэтому запрет получает и сама нулевая
	// пара, и все пары товара с более далёким сроком. Гасит оба канала: скидки
	// нет ни на сайте, ни в ТГ. Ставит флаг Evaluate.
	BlockedByGeneralZero bool

	// BlockedByTelegramZero — пара накрыта запретом на ПОПАДАНИЕ В ТГ: у товара
	// есть пара с ручным нулём в ТГ-колонке, и её срок не позже этой (тот же
	// каскад, решение владельца 10.11.2026). Сайт при этом живёт обычной жизнью:
	// лестница по сроку, избыток и постоянная скидка считаются и пишутся как без
	// запрета — режется только ТГ-канал (план рассылки, подъём, метка (ТГ)).
	BlockedByTelegramZero bool

	// То, что стоит в БД: Applied — эффективная скидка канала (ручная
	// перекрывает plain), AppliedPlain — значение plain-колонки,
	// SourceRaw — метка источника plain-значения (product_stock.discount_source).
	Applied      *int16
	AppliedPlain *int16
	SourceRaw    string
	// GeneralOwner/TelegramOwner — владельцы стоящих значений колонок
	// (product_stock.discount_general_owner / discount_telegram_owner): кто
	// поставил значение — движок по избытку/ступени по сроку или ТГ-день
	// (эскалация). По владельцу расчёт снимает своё значение, когда основание
	// ушло; неизвестный владелец не трогается вовсе.
	GeneralOwner  discounts.Owner
	TelegramOwner discounts.Owner
	TelegramPlain *int16 // план ТГ-колонки: её пишет только ТГ-день (14:00/16:00)
	// TelegramPosted — лот попал в ОПУБЛИКОВАННУЮ рассылку сегодняшнего ТГ-дня
	// (пост чата скидок уже у подписчиков, см. discounts.Input.TelegramPosted).
	// По нему AppliedRow решает, показывать ли значение рассылки: записанная
	// планом ТГ-колонка до поста будущим не хвастается.
	TelegramPosted bool
	// TelegramManual — ручная скидка ТГ-канала: метка «ТГ» важнее plain — так же,
	// как ручная сайта важнее его plain-колонки.
	TelegramManual *int16
	// SurplusPlanQty — план продаж по паре группы избытка, шт: сколько её остатка
	// надо продать, чтобы коэффициент группы стал < 1 (раскладка FIFO). Им
	// печатается количество в отчёте и дайджесте; 0 — пара вне раскладки.
	SurplusPlanQty int64
}

// Desired — какой источник должен победить по кандидатам дня (приоритет
// ручная → срок → избыток). nil — ни один источник скидку не даёт.
// Замороженная ручным нулём пара даёт (0, SourceManual): скидки-значения нет,
// но источник есть — это «скидка 0 %», а не «скидки нет» (см. Frozen); при
// действующей постоянной скидке поставщика вместо нуля побеждает она.
func (p PairState) Desired() (*int16, discounts.Source) {
	if p.BlockedByGeneralZero && p.Manual == nil {
		// Каскадный запрет менеджера гасит движок (ступень по сроку, избыток):
		// по паре остаётся только постоянная скидка поставщика — пол канала,
		// который запрет не снимает (решение владельца 22.12.2026).
		return discounts.Resolve(nil, p.Permanent, nil, nil)
	}
	return discounts.Resolve(p.Manual, p.Permanent, p.Expiry, p.Surplus)
}

// Frozen — пара заморожена ручным нулём: ручная скидка задана и равна 0
// («скидка 0 %», решение владельца, сентябрь 2026) либо пара накрыта каскадным
// запретом менеджера. ДВИЖОК такую пару не трогает вовсе: ни ступени по сроку,
// ни избытка, plain не поднимает, уведомлений «пора X %» не шлёт, в план
// ТГ-слота и дайджест не берёт (см. expiryWrites/surplusWrites/activeLocked/
// slotEligible). Ручная > 0 работает как раньше: значение держит ручная,
// автомат может поднимать только plain-колонку выше неё.
//
// Постоянная скидка поставщика — не движок: она остаётся полом канала и под
// запретом (решение владельца 22.12.2026), поэтому её записи смотрят на
// floorKept и zeroManual, а не на Frozen.
func (p PairState) Frozen() bool {
	return p.BlockedByGeneralZero || zeroManual(p.Manual)
}

// TelegramBanned — пара не попадает в ТГ: ручной ноль в ТГ-колонке у неё самой
// либо каскадный запрет от более близкого срока. Сайт такая пара живёт как
// обычно (см. BlockedByTelegramZero): режется только план рассылки, подъём и
// метка (ТГ).
func (p PairState) TelegramBanned() bool {
	return p.BlockedByTelegramZero || zeroManual(p.TelegramManual)
}

// zeroManual — ручная скидка задана нулём: «0 %», а не «скидки нет».
func zeroManual(v *int16) bool {
	return v != nil && *v == 0
}

// floorKept — постоянная скидка поставщика действует на паре и переживает
// запрет движка: ручной ноль её не отменяет (ноль — запрет расчёта, а не отказ
// от скидки поставщика), остаток у пары есть, ручная > 0 значение не держит
// (решение владельца 22.12.2026).
func (p PairState) floorKept() bool {
	if p.Permanent == nil || *p.Permanent <= 0 || p.Qty <= 0 {
		return false
	}

	return p.Manual == nil || *p.Manual == 0
}

// banThresholds — пороги каскадных запретов по товару: самый близкий срок среди
// пар с ручным нулём ОТДЕЛЬНО по каждой колонке (решение владельца 10.11.2026).
//
//   - site — ноль в колонке сайта: полный запрет скидки, гасит оба канала;
//   - tg   — ноль в ТГ-колонке: запрет только попадания в ТГ, сайт живёт.
//
// Пары с годностью не раньше порога автоматических скидок не получают вовсе.
// nil — соответствующего запрета нет.
func banThresholds(lots []discounts.Input) (site, tg *time.Time) {
	for _, in := range lots {
		if zeroManual(in.GeneralManual) && (site == nil || in.BestBefore.Before(*site)) {
			bb := in.BestBefore
			site = &bb
		}
		if zeroManual(in.TelegramManual) && (tg == nil || in.BestBefore.Before(*tg)) {
			bb := in.BestBefore
			tg = &bb
		}
	}
	return site, tg
}

// TelegramActive — у пары стоит ручная скидка ТГ-канала (> 0): пара в работе,
// даже если расчётного кандидата у неё нет. Ноль не считается: 0 % — «скидки
// нет».
func (p PairState) TelegramActive() bool {
	return p.TelegramManual != nil && *p.TelegramManual > 0
}

// windowResolve — значение пары для окна, отчёта и подсветки «Сроков»: кандидат
// дня (ручная сайта → срок → избыток), а если кандидата нет, но стоит ручная
// ТГ-скидка — сама она с меткой ТГ-канала.
//
// Решение владельца 29.09.2026: ручная ТГ занимает место в окне, как поставленная
// движком — её вводит менеджер, а сайт получает значение подъёмом 16:00 (см.
// raiseWrites). До этого ручная ТГ жила только в ТГ-колонке и окно её не видело.
func (p PairState) windowResolve() (*int16, discounts.Source) {
	percent, src := p.Desired()
	if percent != nil {
		return percent, src
	}
	if p.TelegramActive() {
		return copyDiscount(p.TelegramManual), discounts.SourceTelegramManual
	}

	return nil, discounts.SourceNone
}

// Row — строка отчёта/реестра по паре (канал сайта) по КАНДИДАТАМ дня: что
// должен победить расчёт (ручная → срок → избыток). Ею собраны окно страницы
// «Скидки», очередь допродажи и подсветка «Сроков» — там вопрос «что в работе».
// Для отчёта людям (дайджест) нужна строка по факту: см. AppliedRow.
func (p PairState) Row() discounts.Row {
	percent, src := p.windowResolve()

	return p.rowWith(percent, src)
}

// AppliedRow — строка отчёта ПО ФАКТУ: что стоит в каналах пары сейчас. Ею
// собран дайджест (09:00 и /discounts): скидка дня, которая встанет только с
// планом 14:00, в отчёт не попадает — до рассылки менеджеры по продажам видят
// скидки вчерашнего дня, новые встают вместе с рассылкой (решение владельца
// 29.09.2026). Динамика дня при этом цела: план слота и уведомления считаются по
// кандидатам (Desired), а не по этой строке.
//
// Значение: скидка, которая действует СЕЙЧАС. Действует она из ТГ-колонки, если
// лот уже в ОПУБЛИКОВАННОЙ рассылке (post у подписчиков, TelegramPosted) и её
// значение выше скидки сайта (позиция рассылки: до подъёма 16:00) — тогда строка
// печатается значением рассылки; иначе — скидкой канала сайта как она стоит в
// БД (ручная важнее plain). Запись ТГ-колонки планом 14:00 сама по себе фактом не
// считается: до поста 15:00 это будущая скидка (жалоба владельца 01.12.2026 —
// в дайджесте после 14:00 стояли (ТГ) с ещё не действующей скидкой).
func (p PairState) AppliedRow() discounts.Row {
	percent, src := p.appliedValue()
	if p.telegramMailed() {
		percent, src = p.telegramValue(), p.telegramSource()
	}

	return p.rowWith(percent, src)
}

// telegramMailed — значение рассылки уже у подписчиков: лот попал в
// ОПУБЛИКОВАННУЮ рассылку ТГ-дня (TelegramPosted — shop_message_id поста
// заполнен). Ручная ТГ, поставленная до рассылки, в отчёт по факту не попадает:
// сайт её ещё не видел, он получит её подъёмом 16:00 (решение владельца
// 24.09.2026, доработка 26.11.2026 — раньше хватало одного «выше сайта», и 40 %
// ручной ТГ светились в актуальных с утра; 01.12.2026 — раньше хватало
// записанной планом ТГ-колонки, и план 14:00 светился до поста).
func (p PairState) telegramMailed() bool {
	if !p.TelegramPosted {
		return false
	}

	return p.telegramPlanned()
}

// telegramPlanned — ТГ-колонка держит значение выше сайта: в ней план ТГ-дня,
// записанный в 14:00. Это «что в работе», а не «что уже у подписчиков»: окно
// ёмкости и очередь допродажи считаются по нему (windowRows), отчёт по факту —
// по telegramMailed (публикация поста).
func (p PairState) telegramPlanned() bool {
	if !p.telegramAboveSite() {
		return false
	}

	return p.TelegramPlain != nil && *p.TelegramPlain > 0
}

// telegramSource — откуда взято значение рассылки: ручная ТГ (её ввёл менеджер)
// или plain-колонка ТГ. Метка сайта здесь не годится — она описывает другое
// значение (26.11.2026: 40 % из ТГ печатались как «постоянная»).
func (p PairState) telegramSource() discounts.Source {
	if p.TelegramManual != nil && *p.TelegramManual > 0 {
		return discounts.SourceTelegramManual
	}

	return p.plainSource()
}

// rowWith — строка отчёта из готовых значения и метки источника: подпись пары,
// метка канала, коэффициент и количество — одинаковы для строки по кандидатам и
// строки по факту, различаются только значение и источник.
func (p PairState) rowWith(percent *int16, src discounts.Source) discounts.Row {
	row := discounts.Row{
		ProductID:  p.ProductID,
		Name:       p.Name,
		BestBefore: p.BestBefore,
		Source:     src,
		Telegram:   p.telegramAboveSite(),
		DaysLeft:   p.DaysLeft,
		// Группа — только у пар, где избыток и есть стоящая скидка. Если
		// ступень по сроку глубже (или есть ручная), пара печатается своим
		// источником, а не «избытком»: иначе в таблице стояло «избыток» при
		// скидке 30 % (жалоба владельца, 23.09.2026).
		SurplusGroup: p.SurplusGroup && src == discounts.SourceSurplus,
		// Постоянная скидка место в окне не занимает — окно её пропускает мимо
		// счётчика ёмкости (BuildDigest, windowOf). Но только там, где она и
		// есть стоящая скидка: постоянная у пары плюс ступень по сроку выше неё
		// слотовой позицию не делают (ступень на сайт не попадает: место занято,
		// подъём вне КТ-дня запрещён — иначе пара держала бы слот фантомом,
		// 25.11.2026: Ти-Бон 5 % против ступени 10 % — 11 активных при ёмкости 12).
		// А вот ручная и избыток реально ложатся поверх постоянной (owner=manual /
		// surplus в БД) — такая позиция слот занимает, иначе товар печатался
		// дважды: ручная в актуальных, а избыток на дальнем сроке — в хвосте
		// постоянных мимо правила «одна карточка товара» (Ти-Бон 07.12 30 % +
		// 28.12 10 %, 25.11.2026).
		// Ручная ТГ-скидка — тот же случай: значение её, сайт получит его
		// подъёмом 16:00, пара слот занимает (26.11.2026: 40 % ручная ТГ на
		// Ти-Боне считалась постоянной, слот не занимала, и товар печатался
		// дважды — 07.12 в актуальных и 28.12 в хвосте постоянных).
		Permanent: p.Permanent != nil &&
			src != discounts.SourceManual &&
			src != discounts.SourceTelegramManual &&
			src != discounts.SourceSurplus,
	}
	if percent != nil {
		row.Percent = *percent
	}
	if p.HasSurplus {
		row.Coeff = p.Coeff
	}
	// Количество, попавшее в скидку (ответ владельца 24.09.2026): у избытка —
	// план продаж по паре, у ручных и сроковых — весь остаток пары.
	if src == discounts.SourceSurplus {
		row.Qty = p.SurplusPlanQty
	} else {
		row.Qty = p.Qty
	}

	return row
}

// windowRow — строка пары для окна ёмкости и очереди допродажи: «что в работе».
// От AppliedRow отличается тем, что значение ТГ-колонки, записанное планом
// 14:00, здесь видно сразу: позиция рассылки занимает место в окне с плана, а
// не с публикации поста (решение владельца 24.09.2026 — за окно отвечает «что в
// работе», за отчёт по факту — AppliedRow).
func (p PairState) windowRow() discounts.Row {
	percent, src := p.appliedValue()
	if p.telegramPlanned() {
		percent, src = p.telegramValue(), p.telegramSource()
	}

	return p.rowWith(percent, src)
}

// appliedValue — скидка канала сайта как она стоит в БД: эффективное значение
// (ручная важнее plain — Applied считает ровно это перекрытие). Скидки нет →
// (nil, SourceNone).
func (p PairState) appliedValue() (*int16, discounts.Source) {
	percent := positiveDiscount(p.Applied)
	if percent == nil {
		return nil, discounts.SourceNone
	}
	// Ручной ноль — запрет движка, а стоящее значение пары — постоянная скидка
	// поставщика: метка строки постоянная, а не ручная (22.12.2026).
	if zeroManual(p.Manual) && p.GeneralOwner == discounts.OwnerPermanent {
		return percent, discounts.SourcePermanent
	}
	if manualDiscount(p.Manual) != nil {
		return percent, discounts.SourceManual
	}

	return percent, p.plainSource()
}

// plainSource — метка стоящего plain-значения: из БД
// (product_stock.discount_source), а если метки в БД нет — метка кандидата дня
// (колонка появилась позже части значений, и пустая метка не значит «без
// источника»).
func (p PairState) plainSource() discounts.Source {
	switch p.SourceRaw {
	case discounts.ReasonManual:
		return discounts.SourceManual
	case discounts.ReasonExpiry:
		return discounts.SourceExpiry
	case discounts.ReasonSurplus:
		return discounts.SourceSurplus
	case discounts.ReasonPermanent:
		// Метка постоянной скидки в БД: строка отчёта печатается ею, а не
		// подписью расчётного кандидата (03.11.2026).
		return discounts.SourcePermanent
	}
	_, src := p.Desired()
	return src
}

// telegramValue — скидка ТГ-колонки как она стоит в БД: ручная ТГ важнее plain
// (так же, как ручная сайта важнее его plain-колонки). nil — ТГ-скидки нет.
func (p PairState) telegramValue() *int16 {
	if p.TelegramBanned() {
		return nil // ручной ноль ТГ — «в ТГ не идём», а не скидка 0 %
	}
	return effectiveDiscount(p.TelegramManual, p.TelegramPlain, discounts.OwnerNone)
}

// telegramAboveSite — скидка живёт в ТГ-колонке: её значение (ручная в ТГ
// важнее plain — как и на сайте) строго выше эффективной скидки сайта. Пока
// подъём (16:00) не довёл general до плана, строка печатается меткой (ТГ);
// после — своим источником. Отдельного переключателя нет: флаг читается из
// данных при каждой сборке строки (решение владельца 24.09.2026).
func (p PairState) telegramAboveSite() bool {
	tg := p.telegramValue()
	if tg == nil || *tg <= 0 {
		return false
	}
	site := p.Applied
	return site == nil || *tg > *site
}

// SurplusPairs — пары, у которых избыток есть сейчас (кандидаты на обновление
// оборота: у них решение может уйти в любой момент).
func SurplusPairs(pairs []PairState) []string {
	seen := make(map[string]struct{})
	ids := make([]string, 0, len(pairs))
	for _, p := range pairs {
		if !p.HasSurplus {
			continue
		}
		if _, ok := seen[p.ProductID]; ok {
			continue
		}
		seen[p.ProductID] = struct{}{}
		ids = append(ids, p.ProductID)
	}
	return ids
}

// Evaluate — состояния всех пар входа на момент расчёта.
//
// rates — действующий средний оборот за период (шт) от модуля средних продаж
// (шов Turnover): для кандидатов — свежий (RefreshCurrent), для остальных —
// сохранённый (Averages). Единственный источник оборота: своих запросов к
// таблицам оборота у расчёта нет. Товар без данных (нет в карте либо оборот
// <= 0) избытка не получает — решение владельца 14.09.2026.
//
// today — дата расчёта (локальная дата склада, время обнуляется).
func Evaluate(inputs []discounts.Input, rates map[string]float64, today time.Time) []PairState {
	day := beginningOfDay(today)

	out := make([]PairState, 0, len(inputs))
	byProduct := groupByProduct(inputs)

	for _, pid := range orderProducts(inputs) {
		lots := byProduct[pid]
		siteBan, tgBan := banThresholds(lots)
		var cum int64
		first := len(out)
		for _, in := range lots {
			cum += in.Qty
			state := evaluatePair(in, cum, rates, day)
			if siteBan != nil && !in.BestBefore.Before(*siteBan) {
				state.BlockedByGeneralZero = true
			}
			if tgBan != nil && !in.BestBefore.Before(*tgBan) {
				state.BlockedByTelegramZero = true
			}
			out = append(out, state)
		}
		applySurplusGroup(out[first:])
		applyPlanQty(out[first:])
	}

	return out
}

// applySurplusGroup — группа избытка товара по опоре A (решение владельца
// 23.09.2026): избыток на сроке распространяется на все более близкие сроки
// товара. Пары товара идут по возрастанию срока, поэтому идём от дальнего к
// ближнему с накопленным максимумом коэффициента: пока он > 1 (избыток есть у
// этой пары или у любой более далёкой), пара в группе. Группа — общий префикс до
// самого дальнего избыточного срока: пары за ним избытка не имеют и скидки не
// получают.
//
// Паре без своего избытка ставится скидка 10 % (кандидат Surplus) и коэффициент
// группы — им она и печатается. Снятие избытка отдельного кода не требует:
// участие пересчитывается здесь же из коэффициентов, а запись в БД уходит по
// HasSurplus (метку источника снимает модуль, см. surplusWrites).
func applySurplusGroup(pairs []PairState) {
	var maxCoeff float64
	for i := len(pairs) - 1; i >= 0; i-- {
		if pairs[i].Coeff > maxCoeff {
			maxCoeff = pairs[i].Coeff
		}
		if maxCoeff <= 1 {
			continue
		}
		if pairs[i].DaysLeft <= 0 {
			continue // просроченная пара в группу не входит: скидка ей не нужна
		}
		pairs[i].SurplusGroup = true
		if pairs[i].HasSurplus {
			continue
		}
		percent := discounts.SurplusPercent()
		pairs[i].Surplus = &percent
		pairs[i].HasSurplus = true
		pairs[i].Coeff = maxCoeff
	}
}

// evaluatePair — состояние одной пары; cumQty уже включает её остаток.
func evaluatePair(in discounts.Input, cumQty int64, rates map[string]float64, day time.Time) PairState {
	daysLeft := daysBetween(day, in.BestBefore)

	periodDays := in.PeriodDays
	if periodDays <= 0 {
		// Дни периода по ряду оборота: недельный — 7, месячный — 30
		// (решение владельца 14.09.2026, черновик §12).
		periodDays = monthDays
		if in.TrackWeekly {
			periodDays = weekDays
		}
	}
	// Оборот приходит ТОЛЬКО швом модуля средних продаж: своего SQL по его
	// таблицам расчёт не делает. Товара нет в карте — данных о продажах нет.
	turnover := rates[in.ProductID]
	rate := discounts.DailyRate(turnover, periodDays)
	hasRate := rate > 0

	p := PairState{
		Key:            discounts.LotKey{ProductID: in.ProductID, BestBefore: beginningOfDay(in.BestBefore)},
		ProductID:      in.ProductID,
		Name:           in.Name,
		GroupName:      in.GroupName,
		ShortList:      in.ShortList,
		BestBefore:     in.BestBefore,
		DaysLeft:       daysLeft,
		ShelfLife:      in.ShelfLife,
		Qty:            in.Qty,
		UOM:            in.UOM,
		SalePrice:      in.SalePrice,
		SiteURL:        in.SiteURL,
		CumQty:         cumQty,
		Turnover:       turnover,
		PeriodDays:     periodDays,
		Rate:           rate,
		HasRate:        hasRate,
		Manual:         manualDiscount(in.GeneralManual),
		Permanent:      in.PermanentActive(day),
		Applied:        effectiveDiscount(in.GeneralManual, in.GeneralPlain, discounts.ParseOwner(in.GeneralOwner)),
		AppliedPlain:   positiveDiscount(in.GeneralPlain),
		SourceRaw:      in.DiscountSource,
		GeneralOwner:   discounts.ParseOwner(in.GeneralOwner),
		TelegramOwner:  discounts.ParseOwner(in.TelegramOwner),
		TelegramPlain:  positiveDiscount(in.TelegramPlain),
		TelegramPosted: in.TelegramPosted,
		// Ручная скидка ТГ-канала: без этой строки движок её не видел вовсе
		// (telegramValue падал на план), и пара с ручной ТГ не попадала в окно
		// (дефект найден 29.09.2026).
		TelegramManual: manualDiscount(in.TelegramManual),
	}

	if in.ShelfLife != nil {
		if expiry := discounts.ExpiryPercent(*in.ShelfLife, daysLeft); expiry > 0 {
			p.Expiry = &expiry
		}
	}

	if coef, ok := discounts.SurplusCoeff(cumQty, rate, daysLeft); ok {
		percent := discounts.SurplusPercent()
		p.Surplus = &percent
		p.Coeff = coef
		p.HasSurplus = true
	} else if hasRate {
		// Коэффициент без избытка полезен в отчёте (видно, насколько близко).
		p.Coeff = coef
	}

	return p
}

// groupByProduct — лоты по товарам в порядке возрастания срока (FIFO:
// накопленный остаток считается по передним парам).
func groupByProduct(inputs []discounts.Input) map[string][]discounts.Input {
	out := make(map[string][]discounts.Input, len(inputs))
	for _, in := range inputs {
		out[in.ProductID] = append(out[in.ProductID], in)
	}
	for pid := range out {
		lots := out[pid]
		slices.SortStableFunc(lots, func(a, b discounts.Input) int {
			return a.BestBefore.Compare(b.BestBefore)
		})
		out[pid] = lots
	}
	return out
}

// orderProducts — товары в порядке первого появления во входе (стабильный
// порядок отчёта при равных ключах сортировки).
func orderProducts(inputs []discounts.Input) []string {
	seen := make(map[string]struct{}, len(inputs))
	order := make([]string, 0, len(inputs))
	for _, in := range inputs {
		if _, ok := seen[in.ProductID]; ok {
			continue
		}
		seen[in.ProductID] = struct{}{}
		order = append(order, in.ProductID)
	}
	return order
}

// effectiveDiscount — эффективная скидка канала: ручная перекрывает plain
// КАК ЕСТЬ, включая заданный ноль («0 %», пара заморожена). Исключение —
// постоянная скидка поставщика: ручной ноль это запрет движка, а не отказ от
// скидки поставщика, поэтому значение с владельцем permanent он не перекрывает
// (решение владельца 22.12.2026). plain применяется, только если ручной нет;
// легаси-ноль в plain-колонке значит «скидки нет» (движок туда нулей не пишет).
// Решение владельца, сентябрь 2026 (было «0 = NULL» для обеих колонок, 14.09.2026).
func effectiveDiscount(manual, plain *int16, owner discounts.Owner) *int16 {
	if v := manualDiscount(manual); v != nil {
		if *v == 0 && owner == discounts.OwnerPermanent {
			return positiveDiscount(plain)
		}
		return v
	}
	return positiveDiscount(plain)
}

// manualDiscount — ручная скидка как она есть: nil — ручного применения нет,
// заданное значение (в том числе 0 — «скидка 0 %») применяется. Отрицательное
// значение — мусор из БД (запись валидируется 0..100), как и в discounts.Resolve.
func manualDiscount(v *int16) *int16 {
	if v == nil || *v < 0 {
		return nil
	}
	return v
}

// positiveDiscount — plain-скидка, если она задана и больше нуля; иначе nil
// (ноль в plain-колонке — legacy-«скидки нет», репозиторий отдаёт значение
// как есть, трактовку держит домен).
func positiveDiscount(v *int16) *int16 {
	if v == nil || *v <= 0 {
		return nil
	}
	return v
}

// beginningOfDay — дата без времени (локальная дата склада).
func beginningOfDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// daysBetween — число календарных дней между датами (без часовых поясов:
// обе даты приводятся к своим суткам).
func daysBetween(from, to time.Time) int {
	f := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
	t := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.UTC)
	return int(t.Sub(f) / (24 * time.Hour))
}

// applyPlanQty — план продаж по парам группы избытка: сколько остатка каждой
// пары надо продать, чтобы коэффициент группы стал < 1 (раскладка FIFO, см.
// SurplusSalePlan). Нужен для печати количества в отчёте и дайджесте; слот
// считает ту же раскладку сам — там к плану добавляются остаток на момент
// плана и место в ёмкости.
func applyPlanQty(pairs []PairState) {
	_, sales := SurplusSalePlan(pairs)
	if len(sales) == 0 {
		return
	}
	byKey := make(map[discounts.LotKey]int64, len(sales))
	for _, s := range sales {
		byKey[s.Key] = s.Qty
	}
	for i := range pairs {
		if qty, ok := byKey[pairs[i].Key]; ok {
			pairs[i].SurplusPlanQty = qty
		}
	}
}
