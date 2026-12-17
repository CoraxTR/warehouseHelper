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
}

// Repository — хранилище модуля (реализует *postgres.PGClient).
type Repository interface {
	// SaveCZ2Codes — заказ (uuid + name) и коды его позиций; возвращает,
	// сколько кодов реально добавлено (повторный скан того же кода не ошибка).
	SaveCZ2Codes(ctx context.Context, orderID, orderName string, codes []cz2.Code) (int, error)
	// CZ2CodesByOrderName — сохранённые коды заказа по его номеру (name).
	CZ2CodesByOrderName(ctx context.Context, orderName string) ([]cz2.Code, error)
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
		return nil, fmt.Errorf("позиции заказа %s: %w", id, err)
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
		if !marking.Analyze(s).OK {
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

// OrderCodes — сохранённые коды заказа по его номеру (name): из них
// «Просмотреть» печатает DataMatrix. Пустой ответ — ErrOrderNotFound.
func (uc *UseCase) OrderCodes(ctx context.Context, orderName string) (string, []cz2.Code, error) {
	name := strings.TrimSpace(orderName)
	if name == "" {
		return "", nil, cz2.ErrEmptyOrderName
	}
	codes, err := uc.repo.CZ2CodesByOrderName(ctx, name)
	if err != nil {
		return "", nil, fmt.Errorf("коды заказа %s: %w", name, err)
	}
	if len(codes) == 0 {
		return "", nil, cz2.ErrOrderNotFound
	}

	return name, codes, nil
}
