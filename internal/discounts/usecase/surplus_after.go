// Имитация приёмки: «что будет с избытком, если принять посчитанное».
//
// Формула — та же, что у скидки по избытку (Q > v × D, см. Evaluate), поэтому
// числа финала приёмки не расходятся с движком скидок: приход добавляется в
// снапшот входа как ещё несколько лотов, дальше считается штатный Evaluate.
// Своего SQL по стоку и своего оборота здесь нет — снапшот даёт Repository,
// скорость продаж — шов Turnover модуля средних продаж.
package usecase

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"warehouseHelper/internal/discounts"
	"warehouseHelper/internal/metrics"
)

// SurplusAfter — пары, у которых ПОСЛЕ приёмки incoming будет избыток: остаток
// к сроку (FIFO, накопленно) больше того, что успеет продаться (v × D).
//
// Отдаются только пары со СВОИМ избытком (coef > 1); расширение на группу
// (applySurplusGroup) здесь не нужно: приёмке нужен ответ «сколько лишнего и по
// какой срок», а не список лотов со скидкой 10 %. Товар без данных оборота
// (v ≤ 0) и просроченная пара избытка не имеют — в ответ не попадают.
// Приход по товару, которого в стоке нет вовсе, тоже участвует: товар мог
// распродаться, и вся принятая партия станет сверх оборота.
func (uc *UseCase) SurplusAfter(ctx context.Context, now time.Time, incoming []discounts.IncomingLot) ([]discounts.SurplusForecast, error) {
	done := metrics.Track("discounts", "SurplusAfter")
	defer done()

	today := beginningOfDay(now)

	inputs, err := uc.loadInputs(ctx, today)
	if err != nil {
		return nil, err
	}
	inputs = mergeIncoming(inputs, incoming)

	rates, err := uc.turnover.Averages(ctx, inputProductIDs(inputs))
	if err != nil {
		return nil, fmt.Errorf("оборот товаров расчёта: %w", err)
	}

	pairs := Evaluate(inputs, rates, today)

	out := make([]discounts.SurplusForecast, 0, 8)
	for _, p := range pairs {
		coef, ok := discounts.SurplusCoeff(p.CumQty, p.Rate, p.DaysLeft)
		if !ok {
			continue
		}
		// PlannedQty — сколько ориентировочно продадим до срока, тем же
		// округлением, что и в SurplusLots: числа отчёта не должны отличаться
		// от чисел чата управления на ту же пару.
		planned := int64(math.Round(p.Rate * float64(p.DaysLeft)))
		if excess := p.CumQty - planned; excess > 0 {
			out = append(out, discounts.SurplusForecast{
				ProductID:  p.ProductID,
				Name:       p.Name,
				BestBefore: p.BestBefore,
				Qty:        p.Qty,
				CumQty:     p.CumQty,
				PlannedQty: planned,
				Excess:     excess,
				Coeff:      coef,
			})
		}
	}

	return out, nil
}

// mergeIncoming — снапшот входа с подмешанным приходом: к лоту того же товара и
// срока добавляется количество, иначе лот заводится новый (входных данных у
// него ровно столько, сколько знает приёмка: товар, срок, штуки, срок годности и
// ряд оборота). Копия обязательна — inputs пришёл из репозитория и может
// переиспользоваться вызывающим.
func mergeIncoming(inputs []discounts.Input, incoming []discounts.IncomingLot) []discounts.Input {
	if len(incoming) == 0 {
		return inputs
	}

	out := slices.Clone(inputs)
	idx := make(map[discounts.LotKey]int, len(out))
	for i, in := range out {
		idx[discounts.LotKey{ProductID: in.ProductID, BestBefore: beginningOfDay(in.BestBefore)}] = i
	}

	for _, lot := range incoming {
		if lot.ProductID == "" || lot.Qty <= 0 {
			continue
		}
		day := beginningOfDay(lot.BestBefore)
		key := discounts.LotKey{ProductID: lot.ProductID, BestBefore: day}
		if i, ok := idx[key]; ok {
			out[i].Qty += lot.Qty
			continue
		}
		idx[key] = len(out)
		out = append(out, discounts.Input{
			ProductID:   lot.ProductID,
			Name:        lot.Name,
			ShelfLife:   lot.ShelfLife,
			TrackWeekly: lot.TrackWeekly,
			BestBefore:  day,
			Qty:         lot.Qty,
		})
	}

	return out
}
