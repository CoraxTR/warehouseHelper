// Предпросмотр плана дня: страница «Скидки» показывает, что уйдёт складу в
// рассылке 14:00. Расчёт тот же, что у RunSlotPlan, но без записи, истории и
// маркеров дня — предпросмотр ничего не меняет.
package usecase

import (
	"context"
	"fmt"
	"time"

	"warehouseHelper/internal/discounts"
)

// DayPlanPreview — предпросмотр плана дня для страницы «Скидки»: текст, который
// получит чат склада, и счётчики по раскладке плана.
type DayPlanPreview struct {
	// Text — тот же отчёт, что уйдёт в чат склада (позиции слота помечены (ТГ),
	// лишние повышения идут своим источником со скидкой сайта сразу).
	Text string
	// SlotCount — позиций в рассылке (ТГ-колонка, сайт поднимется в 16:00).
	SlotCount int
	// ExtraCount — позиций, которым скидка сайта встанет сразу (в рассылку они
	// не идут).
	ExtraCount int
}

// PlanPreview — предпросмотр плана ТГ-слота (14:00) на текущий момент.
//
// capacity — ёмкость слота ТГ (APP_DISCOUNT_TELEGRAM_CAP). Расчёт читает свежий
// вход из БД и оборот (как сам план), но НИЧЕГО не пишет: ни скидок, ни истории
// рассылок, ни маркеров дня. Состав считается на момент вызова: до 14:00 он
// может измениться (приёмка, подбор, ручная правка, продажа пары) — поэтому это
// предпросмотр, а не обещание.
//
// Смысл блока: отчёт (дайджест 09:00, `/discounts`, страница) собирается по
// факту — стоящие скидки, — поэтому скидку дня до 14:00 видно только здесь.
func (uc *UseCase) PlanPreview(ctx context.Context, capacity int) (DayPlanPreview, error) {
	day := beginningOfDay(uc.now())

	inputs, err := uc.repo.LoadDiscountInput(ctx, day)
	if err != nil {
		return DayPlanPreview{}, fmt.Errorf("предпросмотр плана дня: вход: %w", err)
	}
	rates, err := uc.turnover.Averages(ctx, inputProductIDs(inputs))
	if err != nil {
		return DayPlanPreview{}, fmt.Errorf("предпросмотр плана дня: оборот: %w", err)
	}
	prev, err := uc.repo.LastDigestPairs(ctx, day)
	if err != nil {
		return DayPlanPreview{}, fmt.Errorf("предпросмотр плана дня: прошлая рассылка: %w", err)
	}

	pairs := Evaluate(inputs, rates, day)
	plan := buildDayPlan(pairs, prev, capacity)

	// «Сразу на сайт» — только позиции окна ёмкости: за окном скидка живёт
	// кандидатом и до сайта не доходит (window.go), в счётчике её нет.
	win := windowKeys(pairs, uc.WindowCap())
	extra := 0
	for _, s := range plan.extra {
		if _, ok := win[s.pair.Key]; ok {
			extra++
		}
	}

	// Повышение не даёт права стоять в активных сверх окна: пара, у которой
	// действующая скидка поднялась выше постоянной, но чей товар не занимает
	// места в ёмкости, печатается в «доступно для допродажи» (решение
	// владельца 02.12.2026). Постоянные без повышения остаются в активных —
	// они и так стоят на сайте и место в окне не занимают.
	rows := uc.windowRows(pairs, plan.slot)
	admitted := admittedProducts(rows, uc.WindowCap())
	raised := raisedOverPermanent(pairs)

	// Дата в шапке — как у сообщения складу (writeSlot): без неё отчёт печатает
	// нулевой год.
	digest := discounts.BuildDigest(rows, uc.WindowCap())
	digest.Date = uc.now()
	digest = offWindowPlanned(digest, admitted, raised)

	return DayPlanPreview{
		Text:       digest.Text(),
		SlotCount:  len(plan.slot),
		ExtraCount: extra,
	}, nil
}

// admittedProducts — товары, которые занимают место в окне ёмкости: те же
// правила, что у windowRowsByProducts (место занимает карточка, постоянные едут
// сверх окна).
func admittedProducts(rows []discounts.Row, capacity int) map[string]struct{} {
	out := make(map[string]struct{}, capacity)
	for _, r := range windowRowsByProducts(rows, capacity) {
		if r.Permanent {
			continue
		}
		out[r.ProductID] = struct{}{}
	}

	return out
}

// raisedOverPermanent — пары, у которых действующая скидка поднялась выше
// постоянной (ступень по сроку или избыток перекрыли поставщицкие 5 %).
func raisedOverPermanent(pairs []PairState) map[discounts.LotKey]struct{} {
	out := make(map[discounts.LotKey]struct{})

	for _, p := range pairs {
		if p.Permanent == nil {
			continue
		}
		percent, _ := p.Desired()
		if percent != nil && *percent > *p.Permanent {
			out[p.Key] = struct{}{}
		}
	}

	return out
}

// offWindowPlanned — позиции плана, не влезшие в окно ёмкости, уходят в
// «доступно для допродажи»: повышение не даёт права стоять в активных сверх
// окна (решение владельца 02.12.2026). Постоянные без повышения остаются в
// активных — они и так стоят на сайте и место в окне не занимают.
//
// Без этой раскладки постоянная пара с повышением (Портерхаус 14.12 и Ти-Бон
// 14.12, 02.12.2026) печаталась в активных с плановым процентом и меткой (ТГ):
// отчёт визуально раздувался до 14 строк при ёмкости 12.
func offWindowPlanned(d discounts.Digest, admitted map[string]struct{}, raised map[discounts.LotKey]struct{}) discounts.Digest {
	if len(raised) == 0 || len(d.Discounts) == 0 {
		return d
	}

	keep := d.Discounts[:0]
	for _, r := range d.Discounts {
		if plannedOutside(r, admitted, raised) {
			d.Surplus = append(d.Surplus, r)

			continue
		}
		keep = append(keep, r)
	}
	d.Discounts = keep
	discounts.Sort(d.Surplus)

	return d
}

// plannedOutside — строка с повышением поверх постоянной, чей товар не занимает
// места в окне ёмкости. Группа избытка сворачивает несколько сроков в одну
// строку, поэтому ключ ищется и по основному сроку, и по каждому сроку группы.
func plannedOutside(r discounts.Row, admitted map[string]struct{}, raised map[discounts.LotKey]struct{}) bool {
	if _, ok := admitted[r.ProductID]; ok {
		return false
	}
	for _, bestBefore := range rowDates(r) {
		if _, ok := raised[discounts.LotKey{ProductID: r.ProductID, BestBefore: bestBefore}]; ok {
			return true
		}
	}

	return false
}

// rowDates — сроки строки отчёта: основной и даты группы избытка.
func rowDates(r discounts.Row) []time.Time {
	if len(r.Dates) == 0 {
		return []time.Time{r.BestBefore}
	}

	return r.Dates
}
