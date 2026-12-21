// Пакет usecase — сценарии модуля «Честный знак 2.0»: разбор заказа из
// МойСклада по ссылке (маркированные товары и сколько штук каждого),
// сохранение отсканированных кодов маркировки и выборка кодов по номеру
// заказа для печати DataMatrix.
package usecase

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	"warehouseHelper/internal/cz2"
	"warehouseHelper/internal/cz2/marking"
	"warehouseHelper/internal/msclient/client"
)

// OrderClient — контракт к МойСкладу (реализует *client.MSAPIClient).
type OrderClient interface {
	// FetchOrderByID — заказ по id: шапка (name, meta позиций).
	FetchOrderByID(ctx context.Context, id string) (*client.MSOrder, json.RawMessage, error)
	// FetchOrderPositionsByHREF — позиции заказа с expand=assortment: имя,
	// внутренний код и trackingType товара приезжают в строке.
	FetchOrderPositionsByHREF(ctx context.Context, o *client.MSOrder) ([]client.MSPosition, []json.RawMessage, error)
	// SearchCustomerOrdersByName — поиск заказа по точному номеру (name):
	// GET customerorder?filter=name=…; номера в МС повторяются год от года.
	SearchCustomerOrdersByName(ctx context.Context, name string) ([]client.MSOrder, error)
}

// Repository — хранилище модуля (реализует *postgres.PGClient).
type Repository interface {
	// SaveCZ2Codes — заказ (uuid + name) и коды его позиций; возвращает,
	// сколько кодов реально добавлено (повторный скан того же кода не ошибка).
	SaveCZ2Codes(ctx context.Context, orderID, orderName string, codes []cz2.Code) (int, error)
	// CZ2OrderCodesByName — последний заведённый заказ с этим номером (name),
	// его коды и сколько всего заказов в базе носят тот же номер.
	CZ2OrderCodesByName(ctx context.Context, orderName string) (cz2.StoredOrder, error)
	// CZ2CodesByOrderUUID — коды заказа по uuid заказа МС (нужно отгрузке).
	CZ2CodesByOrderUUID(ctx context.Context, orderUUID string) ([]cz2.Code, error)
}

// UseCase — сценарии модуля «Честный знак 2.0».
type UseCase struct {
	client OrderClient
	repo   Repository
}

// NewUseCase создаёт сценарии модуля.
func NewUseCase(c OrderClient, repo Repository) *UseCase {
	return &UseCase{client: c, repo: repo}
}

// MarkedOrder — заказ по ссылке/uuid: тянем из МС заказ и позиции, оставляем
// только маркированные товары (trackingType не пустой и не NOT_TRACKED).
func (uc *UseCase) MarkedOrder(ctx context.Context, rawLink string) (*cz2.Order, error) {
	id, ok := marking.ParseOrderID(rawLink)
	if !ok {
		return nil, cz2.ErrBadOrderLink
	}
	o, _, err := uc.client.FetchOrderByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("заказ %s: %w", id, err)
	}
	positions, _, err := uc.client.FetchOrderPositionsByHREF(ctx, o)
	if err != nil {
		return nil, fmt.Errorf("позиции заказа %s: %w", o.Name, err)
	}

	res := &cz2.Order{ID: o.ID, Name: o.Name}
	for _, p := range positions {
		if !isMarked(p.Assortment.TrackingType) {
			continue
		}
		qty := int(math.Round(p.Quantity))
		if qty <= 0 {
			continue
		}
		res.Positions = append(res.Positions, cz2.MarkedPosition{
			ProductID:    productIDFromHREF(p.Assortment.Meta.HREF),
			Name:         p.Assortment.Name,
			Qty:          qty,
			TrackingType: p.Assortment.TrackingType,
		})
	}

	return res, nil
}

// FindOrdersByName — заказы МС с этим номером (name) для списка выбора:
// номера повторяются год от года (у 19191 их три: 2021, 2023, 2026),
// поэтому оператор сам выбирает нужный. Свежие сверху; фильтр МС по name
// нестрогий, поэтому имя сверяем точно. Пустой список — заказа с таким
// номером нет. Строка с «:»/«/»/«?» без uuid — чужая ссылка: ErrBadOrderLink.
func (uc *UseCase) FindOrdersByName(ctx context.Context, rawName string) ([]cz2.OrderCandidate, error) {
	name := strings.TrimSpace(rawName)
	if name == "" || strings.ContainsAny(name, ":/?#") {
		return nil, cz2.ErrBadOrderLink
	}
	rows, err := uc.client.SearchCustomerOrdersByName(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("поиск заказа %q в МС: %w", name, err)
	}

	cands := make([]cz2.OrderCandidate, 0, len(rows))
	for _, r := range rows {
		if r.Name == name {
			cands = append(cands, cz2.OrderCandidate{ID: r.ID, Name: r.Name, Moment: r.Moment, Sum: r.Sum})
		}
	}
	slices.SortStableFunc(cands, func(a, b cz2.OrderCandidate) int {
		switch {
		case a.Moment == b.Moment:
			return 0
		case a.Moment == "":
			return 1
		case b.Moment == "":
			return -1
		case a.Moment > b.Moment:
			return -1
		default:
			return 1
		}
	})

	return cands, nil
}

// isMarked: товар маркированный, если у него задан тип маркировки и это не
// «не маркируется» (NOT_TRACKED — значение МС по умолчанию).
func isMarked(trackingType string) bool {
	return trackingType != "" && trackingType != "NOT_TRACKED"
}

// productIDFromHREF достаёт uuid товара из meta.href позиции
// (…/entity/product/<uuid>).
func productIDFromHREF(href string) string {
	if i := strings.LastIndex(href, "/"); i >= 0 && i+1 < len(href) {
		return href[i+1:]
	}

	return href
}

// SaveCodes сохраняет отсканированные коды: чистит строки (раскладка, AIM,
// пробелы), проверяет, что строка похожа на КМ (AI 01 + 21), пустые
// пропускает. Возвращает, сколько кодов реально добавлено (дубли не считаются).
func (uc *UseCase) SaveCodes(ctx context.Context, orderID, orderName string, raw []cz2.Code) (int, error) {
	id, ok := marking.ParseOrderID(orderID)
	if !ok {
		return 0, cz2.ErrBadOrderLink
	}
	name := strings.TrimSpace(orderName)
	if name == "" {
		return 0, cz2.ErrEmptyOrderName
	}

	codes := make([]cz2.Code, 0, len(raw))
	for _, c := range raw {
		s := strings.TrimSpace(c.Code)
		if s == "" {
			continue
		}
		if fixed, changed := marking.FixLayout(s); changed {
			s = fixed
		}
		s = strings.TrimRight(marking.Canonical(s), "\r\n")
		res := marking.Analyze(s)
		if !res.OK {
			if res.BadChars != "" {
				return 0, fmt.Errorf("%w: недопустимые символы %q", cz2.ErrBadCode, res.BadChars)
			}

			return 0, fmt.Errorf("%w: %q", cz2.ErrBadCode, s)
		}
		codes = append(codes, cz2.Code{ProductID: c.ProductID, ProductName: c.ProductName, Code: s})
	}
	if len(codes) == 0 {
		return 0, cz2.ErrNoCodes
	}

	saved, err := uc.repo.SaveCZ2Codes(ctx, id, name, codes)
	if err != nil {
		return 0, fmt.Errorf("сохранение кодов заказа %s: %w", name, err)
	}

	return saved, nil
}

// OrderCodes — коды заказа для «Просмотреть» по его номеру (name): из всех
// заказов с этим номером берём последний заведённый (номера в МС повторяются
// год от года, и коды прошлогоднего заказа к свежему отношения не имеют).
// Пустой ответ — ErrOrderNotFound.
func (uc *UseCase) OrderCodes(ctx context.Context, orderName string) (cz2.OrderCodesView, error) {
	name := strings.TrimSpace(orderName)
	if name == "" {
		return cz2.OrderCodesView{}, cz2.ErrEmptyOrderName
	}
	stored, err := uc.repo.CZ2OrderCodesByName(ctx, name)
	if err != nil {
		return cz2.OrderCodesView{}, fmt.Errorf("коды заказа %s: %w", name, err)
	}
	if len(stored.Codes) == 0 {
		return cz2.OrderCodesView{}, cz2.ErrOrderNotFound
	}

	return cz2.OrderCodesView{Order: stored.Order, Codes: stored.Codes, Others: stored.Total - 1}, nil
}

// MarkedOrderState — состояние маркировки заказа для отгрузки: маркированные
// позиции из МС (сколько штук), отсканированные коды из базы и что не
// добрано. Маркированных позиций нет — Order.Positions пуст, Complete
// истинно, и отгрузка идёт обычным путём.
func (uc *UseCase) MarkedOrderState(ctx context.Context, orderID string) (cz2.OrderCodes, error) {
	order, err := uc.MarkedOrder(ctx, orderID)
	if err != nil {
		return cz2.OrderCodes{}, err
	}
	st := cz2.OrderCodes{Order: *order}
	if len(order.Positions) == 0 {
		return st, nil
	}

	codes, err := uc.repo.CZ2CodesByOrderUUID(ctx, order.ID)
	if err != nil {
		return cz2.OrderCodes{}, fmt.Errorf("коды заказа %s: %w", order.Name, err)
	}
	st.Codes = codes

	have := make(map[string]int, len(order.Positions))
	for _, c := range codes {
		have[c.ProductID]++
	}
	for _, p := range order.Positions {
		if n := have[p.ProductID]; n < p.Qty {
			st.Missing = append(st.Missing, cz2.MissingPosition{
				ProductID: p.ProductID,
				Name:      p.Name,
				Need:      p.Qty,
				Have:      n,
			})
		}
	}

	return st, nil
}
