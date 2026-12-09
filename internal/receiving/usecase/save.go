package usecase

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"warehouseHelper/internal/avgweight"
	"warehouseHelper/internal/metrics"
	"warehouseHelper/internal/receiving"
	"warehouseHelper/internal/stock"
)

// (trackPkg объявлена в первом файле пакета)

// Save принимает приёмку: резолв всех сканов (куски и коробки с
// подсписками), добавление к остаткам через модуль сроков, запись весов,
// отчёт. Коробка принимается «как есть» при расхождении (Mismatch) —
// подсвечивается, но не блокирует.
func (uc *ReceivingUseCase) Save(ctx context.Context, req receiving.SaveRequest) (*receiving.SaveResult, error) {
	done := metrics.Track(trackPkg, "Save")
	defer done()
	cache, err := uc.GetCache(ctx, req.SupplierID)
	if err != nil {
		return nil, err
	}

	units, boxes, err := uc.resolveScans(ctx, cache, req.Scans)
	if err != nil {
		return nil, err
	}

	return uc.apply(ctx, units, boxes)
}

// Preview считает отчёт приёмки, ничего не записывая: остатков, весов и
// уведомлений на этом шаге нет — их пишет только завершение (FinishDraft).
// Это отчёт черновика: страница показывает его до кнопки «Завершить».
func (uc *ReceivingUseCase) Preview(ctx context.Context, supplierID string, scans []receiving.ScanEntry) (*receiving.SaveResult, error) {
	done := metrics.Track(trackPkg, "Preview")
	defer done()
	cache, err := uc.GetCache(ctx, supplierID)
	if err != nil {
		return nil, err
	}

	units, boxes, err := uc.resolveScans(ctx, cache, scans)
	if err != nil {
		return nil, err
	}

	// Отчёт тянет за собой процент остатка срока и имитацию избытка: остатков
	// этот шаг не пишет, поэтому приход в снапшоте стока ещё не учтён — считать
	// можно как есть.
	rows := uc.buildReportWithLife(ctx, units)

	return &receiving.SaveResult{
		Rows:   rows,
		Units:  units,
		Boxes:  boxes,
		Excess: uc.forecastExcess(ctx, rows),
	}, nil
}

// resolveScans резолвит сканы приёмки в куски и коробки без записи: общий
// проход черновика и сохранения.
func (uc *ReceivingUseCase) resolveScans(ctx context.Context, cache *receiving.Cache, scans []receiving.ScanEntry) ([]receiving.Unit, []receiving.Box, error) {
	units := make([]receiving.Unit, 0, len(scans))
	boxes := make([]receiving.Box, 0)
	for _, e := range scans {
		scan, err := uc.Resolve(ctx, cache, e)
		if err != nil {
			return nil, nil, fmt.Errorf("%q: %w", e.Raw, err)
		}
		if scan.Kind == receiving.KindBox {
			box, boxUnits, err := uc.resolveBox(ctx, cache, scan, e)
			if err != nil {
				return nil, nil, fmt.Errorf("коробка %q: %w", e.Raw, err)
			}
			boxes = append(boxes, *box)
			units = append(units, boxUnits...)
			continue
		}
		if err := validateUnitScan(scan); err != nil {
			return nil, nil, fmt.Errorf("%q: %w", e.Raw, err)
		}
		units = append(units, unitOf(scan, false, false))
	}

	if len(units) == 0 {
		return nil, nil, errors.New("нет принятых единиц")
	}

	return units, boxes, nil
}

// apply записывает приёмку: остатки (вместе с уведомлениями о наличии и
// праве на скидку), веса и отчёт. Вызывается только на «Завершить».
func (uc *ReceivingUseCase) apply(ctx context.Context, units []receiving.Unit, boxes []receiving.Box) (*receiving.SaveResult, error) {
	// Отчёт и имитация избытка считаются ДО записи остатков: снапшот стока ещё
	// не содержит этой приёмки. Иначе приход попал бы в расчёт дважды — остатки
	// уже с ним и приход снова.
	rows := uc.buildReportWithLife(ctx, units)
	excess := uc.forecastExcess(ctx, rows)

	// Остатки: лоты (товар, срок) с суммой количества — через модуль сроков.
	if err := uc.stock.AcceptStock(ctx, buildLots(units)); err != nil {
		return nil, fmt.Errorf("принять в остатки: %w", err)
	}

	// Веса принятых единиц: только весовые товары. Запись поштучно,
	// FIFO-лимит, пересчёт среднего и синк каталога/вики — модуль среднего
	// веса; предупреждения его синков уходят в отчёт приёмки.
	var weights []avgweight.WeightRow
	for _, u := range units {
		// Веса — только весовых товаров: у штучных вес не спрашивают и в
		// статистику среднего веса не пишут.
		if u.Weighted && u.WeightG > 0 {
			weights = append(weights, avgweight.WeightRow{ProductID: u.ProductID, WeightG: u.WeightG})
		}
	}
	result := &receiving.SaveResult{Rows: rows, Units: units, Boxes: boxes, Excess: excess}
	if len(weights) > 0 && uc.weights != nil {
		warnings, err := uc.weights.RecordWeights(ctx, weights)
		if err != nil {
			return nil, fmt.Errorf("записать веса: %w", err)
		}
		result.Warnings = translateWeightWarnings(warnings, units)
	}

	return result, nil
}

// forecastExcess — имитация «приняли посчитанное»: избыток по строкам отчёта.
// Зовётся ДО записи остатков (иначе приход посчитается дважды). Ошибка расчёта
// приёмку не роняет: финал напечатает отчёт без избытка, в лог — предупреждение.
func (uc *ReceivingUseCase) forecastExcess(ctx context.Context, rows []receiving.ReportRow) []receiving.ExcessLot {
	if uc.surplus == nil || len(rows) == 0 {
		return nil
	}

	incoming := make([]receiving.IncomingLot, 0, len(rows))
	for _, row := range rows {
		if row.ProductID == "" || row.Qty <= 0 {
			continue
		}
		bestBefore, err := time.Parse(time.DateOnly, row.BestBefore)
		if err != nil {
			continue
		}
		incoming = append(incoming, receiving.IncomingLot{
			ProductID:   row.ProductID,
			Name:        row.ProductName,
			BestBefore:  bestBefore,
			Qty:         row.Qty,
			ShelfLife:   row.ShelfLife,
			TrackWeekly: row.TrackWeekly,
		})
	}
	if len(incoming) == 0 {
		return nil
	}

	lots, err := uc.surplus.SurplusAfter(ctx, time.Now().In(msk), incoming)
	if err != nil {
		slog.Warn("приёмка: избыток после приёмки не посчитан", "err", err)

		return nil
	}

	return lots
}

// translateWeightWarnings заменяет в предупреждениях модуля среднего веса
// id товара на его имя (в отчёте приёмки имя читается, id — нет).
func translateWeightWarnings(warnings []string, units []receiving.Unit) []string {
	if len(warnings) == 0 {
		return nil
	}

	names := make(map[string]string, len(units))
	for _, u := range units {
		if _, ok := names[u.ProductID]; !ok {
			names[u.ProductID] = u.ProductName
		}
	}

	out := make([]string, 0, len(warnings))
	for _, w := range warnings {
		for id, name := range names {
			if name != "" && strings.Contains(w, id) {
				w = strings.Replace(w, id, name, 1)
				break
			}
		}
		out = append(out, w)
	}

	return out
}

// resolveBox резолвит коробку и её подсписок: дети должны быть кусками
// ОДНОГО товара, и он должен совпадать с товаром кода коробки; даты вложений обязаны
// совпадать с датами, вычитанными кодом коробки (расхождение — отказ, решение
// владельца 22.09); факт (кол-во, Σ вес) сверяется с заявленным из кода.
func (uc *ReceivingUseCase) resolveBox(ctx context.Context, cache *receiving.Cache, box *receiving.DecodedScan, e receiving.ScanEntry) (*receiving.Box, []receiving.Unit, error) {
	if len(e.Children) == 0 {
		return nil, nil, errors.New("в коробке нет отсканированных товаров")
	}

	units := make([]receiving.Unit, 0, len(e.Children))
	var (
		firstCode string
	)
	for _, child := range e.Children {
		c, err := uc.Resolve(ctx, cache, child)
		if err != nil {
			return nil, nil, err
		}
		if c.Kind == receiving.KindBox {
			return nil, nil, errors.New("в коробке не может быть другая коробка")
		}
		if err := validateUnitScan(c); err != nil {
			return nil, nil, err
		}
		if err := checkChildDates(c, box); err != nil {
			return nil, nil, err
		}
		if firstCode == "" {
			firstCode = c.InternalCode
		} else if c.InternalCode != firstCode {
			return nil, nil, fmt.Errorf("в коробке товары разных позиций (%s и %s)", firstCode, c.InternalCode)
		}
		units = append(units, unitOf(c, true, false))
	}

	// Товар коробки (из кода) должен совпасть с товаром вложений, иначе на
	// наклейке окажется не та позиция.
	if box.InternalCode != "" && box.InternalCode != firstCode {
		return nil, nil, fmt.Errorf("товар коробки (%s) не совпадает с товаром вложений (%s)", box.InternalCode, firstCode)
	}

	var totalWeight int64
	for _, u := range units {
		totalWeight += u.WeightG
	}
	actualQty := int64(len(units))

	box.ActualQty = actualQty
	box.ActualWeightG = totalWeight
	if box.DeclaredQty != nil && *box.DeclaredQty != actualQty {
		box.Mismatch = true
	}
	// Вес сверяем только у весовых товаров: у штучных веса нет (в коде
	// коробки он может быть заявлен, но сверить его нечем).
	weightedChildren := len(units) > 0 && units[0].Weighted
	if weightedChildren && box.DeclaredWeightG != nil && *box.DeclaredWeightG != totalWeight {
		box.Mismatch = true
	}
	for i := range units {
		units[i].BoxMismatch = box.Mismatch
	}

	return &receiving.Box{
		ProductID:       box.ProductID,
		InternalCode:    box.InternalCode,
		ProductName:     box.ProductName,
		Weighted:        weightedChildren,
		WeightG:         totalWeight,
		Qty:             actualQty,
		ProducedOn:      box.ProducedOn,
		BestBefore:      box.BestBefore,
		DeclaredQty:     box.DeclaredQty,
		DeclaredWeightG: box.DeclaredWeightG,
		Mismatch:        box.Mismatch,
	}, units, nil
}

// checkChildDates сверяет даты вложения с датами, вычитанными КОДОМ коробки:
// код коробки задаёт партию целиком, вложение из другой партии — отказ (в
// отличие от расхождения кол-ва/веса, которое лишь помечается). Даты, которых
// код не нёс (nil), не сверяются; ручные даты партии в сверке не участвуют.
func checkChildDates(child, box *receiving.DecodedScan) error {
	name := child.ProductName
	if name == "" {
		name = child.InternalCode
	}
	if box.DeclaredProducedOn != nil && child.ProducedOn != nil && !child.ProducedOn.Equal(*box.DeclaredProducedOn) {
		return fmt.Errorf("вложение %s: выработка %s не совпадает с выработкой из кода коробки %s — скан не принят",
			name, ruDate(*child.ProducedOn), ruDate(*box.DeclaredProducedOn))
	}
	if box.DeclaredBestBefore != nil && child.BestBefore != nil && !child.BestBefore.Equal(*box.DeclaredBestBefore) {
		return fmt.Errorf("вложение %s: срок годности %s не совпадает со сроком из кода коробки %s — скан не принят",
			name, ruDate(*child.BestBefore), ruDate(*box.DeclaredBestBefore))
	}
	return nil
}

// ruDate — дата в виде «29.09.2026» для текстов ошибок (как показывает страница).
func ruDate(t time.Time) string {
	return t.Format("02.01.2006")
}

// validateUnitScan проверяет обязательные поля куска: товар, срок годности
// (правило/ручной ввод); вес — только весовому товару (штучным не нужен).
func validateUnitScan(s *receiving.DecodedScan) error {
	if s.ProductID == "" || s.InternalCode == "" {
		return errors.New("не определён товар")
	}
	if s.BestBefore == nil {
		return errors.New("не указан срок годности — задайте вручную")
	}
	if !s.Weighted {
		return nil
	}
	if s.WeightG == nil {
		return errors.New("не указан вес — задайте вручную")
	}
	if *s.WeightG <= 0 {
		return errors.New("вес должен быть больше нуля")
	}
	return nil
}

// unitOf превращает скан куска в единицу приёмки.
func unitOf(s *receiving.DecodedScan, inBox, boxMismatch bool) receiving.Unit {
	return receiving.Unit{
		ProductID:    s.ProductID,
		InternalCode: s.InternalCode,
		ProductName:  s.ProductName,
		Weighted:     s.Weighted,
		WeightG:      deref(s.WeightG),
		ProducedOn:   s.ProducedOn,
		BestBefore:   *s.BestBefore,
		InBox:        inBox,
		BoxMismatch:  boxMismatch,
	}
}

func deref(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

// buildLots группирует единицы по (товар, срок) и собирает партии для
// AcceptStock. Производитель берётся из первой единицы партии.
func buildLots(units []receiving.Unit) []stock.LotIn {
	type key struct {
		productID  string
		bestBefore time.Time
	}
	agg := make(map[key]*stock.LotIn)
	order := make([]key, 0, len(units))
	for _, u := range units {
		k := key{u.ProductID, u.BestBefore}
		if _, ok := agg[k]; !ok {
			agg[k] = &stock.LotIn{ProductID: u.ProductID, BestBefore: u.BestBefore, ProducedOn: u.ProducedOn}
			order = append(order, k)
		}
		agg[k].Qty++
	}

	lots := make([]stock.LotIn, 0, len(agg))
	for _, k := range order {
		lots = append(lots, *agg[k])
	}
	return lots
}

// buildReportWithLife — отчёт приёмки с процентом остатка срока годности: сам
// отчёт собирает чистая buildReport, данные о сроке товара добавляет репозиторий.
// Неудача чтения сроков отчёт не роняет — процент просто не печатается
// (предупреждение в лог), приёмка и наклейки остаются в силе.
func (uc *ReceivingUseCase) buildReportWithLife(ctx context.Context, units []receiving.Unit) []receiving.ReportRow {
	rows := buildReport(units)

	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.ProductID != "" {
			ids = append(ids, row.ProductID)
		}
	}
	life, err := uc.repo.LoadProductShelfLife(ctx, ids)
	if err != nil {
		slog.Warn("приёмка: сроки годности товаров отчёта не прочитаны", "err", err)
		return rows
	}

	today := time.Now().In(msk)
	for i := range rows {
		info, ok := life[rows[i].ProductID]
		if !ok || info.ShelfLife == nil {
			continue
		}
		rows[i].ShelfLife = info.ShelfLife
		rows[i].TrackWeekly = info.TrackWeekly
		rows[i].Percent = percentLeft(rows[i].BestBefore, *info.ShelfLife, today)
		rows[i].Level = percentLevel(rows[i].Percent)
	}

	return rows
}

// percentLeft — сколько процентов ОБЩЕГО срока годности товара осталось к дате
// срока партии: (срок партии − сегодня) / products.shelf_life. Срок товара не
// задан (<=0) или дата партии не разобралась — -1 (процента нет). Остаток
// отрицательный (партия просрочена) — 0 %.
func percentLeft(bestBefore string, shelfLife int16, today time.Time) int {
	bb, err := time.Parse(time.DateOnly, bestBefore)
	if err != nil || shelfLife <= 0 {
		return -1
	}

	day := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, time.UTC)
	bb = time.Date(bb.Year(), bb.Month(), bb.Day(), 0, 0, 0, 0, time.UTC)
	left := int(bb.Sub(day).Hours() / 24)

	percent := int(math.Round(float64(left) / float64(shelfLife) * 100))

	return max(0, min(100, percent))
}

// percentLevel — подсветка строки отчёта по остатку срока (решение владельца
// 09.12.2026): меньше половины — красный, меньше трёх четвертей — янтарный.
// Пороги строгие: ровно 50 % и ровно 75 % ещё не подсвечиваются.
func percentLevel(percent int) string {
	switch {
	case percent < 0:
		return ""
	case percent < 50:
		return "crit"
	case percent < 75:
		return "warn"
	}

	return ""
}

// buildReport группирует единицы в строки отчёта:
// весовые — {name} - {срок} - {принято, кг}; штучные — {name} - {срок} - {штук}.
// Ключ строки — товар и срок: у двух товаров бывает одно имя, склеивать их в
// одну строку нельзя (по ProductID считается избыток после приёмки).
func buildReport(units []receiving.Unit) []receiving.ReportRow {
	type key struct {
		productID string
		date      string
	}
	agg := make(map[key]*receiving.ReportRow)
	order := make([]key, 0, len(units))
	for _, u := range units {
		k := key{u.ProductID, u.BestBefore.Format(time.DateOnly)}
		row, ok := agg[k]
		if !ok {
			row = &receiving.ReportRow{
				ProductID:   u.ProductID,
				ProductName: u.ProductName,
				BestBefore:  k.date,
				Weighted:    u.Weighted,
				Percent:     -1, // срок товара ещё не прочитан — процента нет
			}
			agg[k] = row
			order = append(order, k)
		}
		row.Qty++
		if u.Weighted {
			row.QtyKg += float64(u.WeightG) / 1000.0
		}
	}

	// Штучные товары идут без весов: в отчёте — штуки, у весовых — килограммы.
	rows := make([]receiving.ReportRow, 0, len(agg))
	for _, k := range order {
		rows = append(rows, *agg[k])
	}
	slices.SortFunc(rows, func(a, b receiving.ReportRow) int {
		if a.ProductName != b.ProductName {
			return cmp.Compare(strings.ToLower(a.ProductName), strings.ToLower(b.ProductName))
		}
		return cmp.Compare(a.BestBefore, b.BestBefore)
	})
	return rows
}
