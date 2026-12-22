package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// MSDemandRef — ссылка на созданную отгрузку: id (правка комментария, кнопка
// в МС) и номер (name, «0519»).
type MSDemandRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// MSTrackingCode — код маркировки в позиции документа МС. type обязателен
// при создании: без него МС отвечает 400 «поле 'type' не может быть пустым
// или отсутствовать» (проверено на живой отгрузке 17.12.2026).
type MSTrackingCode struct {
	CIS  string `json:"cis"`
	Type string `json:"type,omitempty"`
}

// msTrackingCodeType — тип единичного КМ (без иерархии упаковок).
const msTrackingCodeType = "trackingcode"

// cisCodes — коды маркировки для тела запроса МС (cis + type).
func cisCodes(codes []string) []MSTrackingCode {
	tcs := make([]MSTrackingCode, 0, len(codes))
	for _, c := range codes {
		tcs = append(tcs, MSTrackingCode{CIS: c, Type: msTrackingCodeType})
	}

	return tcs
}

// MSDemandPosition — позиция отгрузки с кодами маркировки: по ней видно,
// проставлены ли в существующей отгрузке коды ЧЗ. Vat/VatEnabled — НДС
// позиции в отгрузке (ставка и признак; false — «БЕЗ НДС»), нужны, чтобы
// перенести его в вывод из оборота.
type MSDemandPosition struct {
	ID         string  `json:"id"`
	Quantity   float64 `json:"quantity"`
	Price      float64 `json:"price"` // копейки; МС отдаёт числом с точкой (799000.0)
	Vat        int     `json:"vat"`
	VatEnabled bool    `json:"vatEnabled"`
	Assortment struct {
		Meta Meta `json:"meta"`
	} `json:"assortment"`
	TrackingCodes []MSTrackingCode `json:"trackingCodes"`
}

// ProductID — uuid товара ассортимента (последний сегмент meta.href).
func (p MSDemandPosition) ProductID() string {
	return hrefID(p.Assortment.Meta.Href)
}

// RetirePosition — позиция вывода из оборота: uuid товара, количество, коды
// маркировки в формате cis (01+GTIN+21+серийник) и цена с НДС как в отгрузке
// (цена — копейки: при нулевой цене МС в выводе сам ставит «БЕЗ НДС»).
type RetirePosition struct {
	ProductID  string
	Quantity   float64
	Codes      []string
	Price      int64
	Vat        int
	VatEnabled bool
}

// AttachTrackingCodes вставляет коды маркировки в шаблон отгрузки
// (PUT /entity/demand/new): в строке позиции, чей товар есть в codesByProduct
// (uuid товара → cis-коды), появляется trackingCodes: [{cis, type}]. Шаблон —
// сырой JSON МС, правим только positions.rows: полная Go-модель ломалась бы
// на каждом новом поле, а нам нужна одна вставка.
func AttachTrackingCodes(template json.RawMessage, codesByProduct map[string][]string) (json.RawMessage, error) {
	if len(codesByProduct) == 0 {
		return template, nil
	}

	var doc map[string]any
	if err := json.Unmarshal(template, &doc); err != nil {
		return nil, fmt.Errorf("разбор шаблона отгрузки: %w", err)
	}
	positions, ok := doc["positions"].(map[string]any)
	if !ok {
		return template, nil
	}
	rows, ok := positions["rows"].([]any)
	if !ok {
		return template, nil
	}
	for _, r := range rows {
		row, ok := r.(map[string]any)
		if !ok {
			continue
		}
		codes := codesByProduct[rowProductUUID(row)]
		if len(codes) == 0 {
			continue
		}
		row["trackingCodes"] = cisCodes(codes)
	}

	out, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("сборка шаблона отгрузки: %w", err)
	}

	return out, nil
}

// rowProductUUID — uuid товара строки шаблона (assortment.meta.href): пустая
// строка, если структура строки неожиданная — тогда код в строку не ставим.
func rowProductUUID(row map[string]any) string {
	assortment, ok := row["assortment"].(map[string]any)
	if !ok {
		return ""
	}
	meta, ok := assortment["meta"].(map[string]any)
	if !ok {
		return ""
	}
	href, ok := meta["href"].(string)
	if !ok {
		return ""
	}

	return hrefID(href)
}

// FetchDemandPositions — позиции отгрузки с expand=assortment: id позиции,
// товар (meta.href) и уже проставленные коды маркировки.
func (msac *MSAPIClient) FetchDemandPositions(parentctx context.Context, demandID string) ([]MSDemandPosition, error) {
	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		endpoint, err := msac.entityEndpoint("demand", demandID, "positions")
		if err != nil {
			return nil, err
		}
		endpoint += "?expand=assortment&limit=100"

		body, resp, err := msac.httpRequest(ctx, http.MethodGet, endpoint, apiKey, http.NoBody)
		if err != nil {
			return nil, err
		}
		defer func() {
			if cerr := resp.Body.Close(); cerr != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", cerr))
			}
		}()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, msAPIError(resp.Status, body)
		}

		var list struct {
			Rows []MSDemandPosition `json:"rows"`
		}
		if err := json.Unmarshal(body, &list); err != nil {
			return nil, fmt.Errorf("failed to unmarshal demand positions: %w", err)
		}

		return list.Rows, nil
	}

	resCh := msac.workerpool.SubmitOther(job)
	select {
	case res := <-resCh:
		if res.Err != nil {
			return nil, fmt.Errorf("FetchDemandPositions failed: %w", res.Err)
		}
		rows, ok := res.Value.([]MSDemandPosition)
		if !ok {
			return nil, errors.New("FetchDemandPositions failed: unexpected value type")
		}

		return rows, nil
	case <-parentctx.Done():
		return nil, parentctx.Err()
	}
}

// SetDemandPositionTrackingCodes — проставляет коды маркировки в позицию
// существующей отгрузки (PUT /entity/demand/{id}/positions/{positionID},
// частичное обновление: шлём только trackingCodes).
func (msac *MSAPIClient) SetDemandPositionTrackingCodes(parentctx context.Context, demandID, positionID string, codes []string) error {
	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		endpoint, err := msac.entityEndpoint("demand", demandID, "positions", positionID)
		if err != nil {
			return nil, err
		}

		reqBody, err := json.Marshal(struct {
			TrackingCodes []MSTrackingCode `json:"trackingCodes"`
		}{TrackingCodes: cisCodes(codes)})
		if err != nil {
			return nil, fmt.Errorf("failed to marshal demand position: %w", err)
		}

		body, resp, err := msac.httpRequest(ctx, http.MethodPut, endpoint, apiKey, bytes.NewReader(reqBody))
		if err != nil {
			return nil, err
		}
		defer func() {
			if cerr := resp.Body.Close(); cerr != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", cerr))
			}
		}()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, msAPIError(resp.Status, body)
		}

		//nolint:nilnil // контракт: успешный ответ без тела
		return nil, nil
	}

	resCh := msac.workerpool.SubmitOther(job)
	select {
	case res := <-resCh:
		if res.Err != nil {
			return fmt.Errorf("SetDemandPositionTrackingCodes failed: %w", res.Err)
		}

		return nil
	case <-parentctx.Done():
		return parentctx.Err()
	}
}

// UpdateDemandDescription — комментарий отгрузки (PUT /entity/demand/{id},
// частичное обновление: шлём только description).
func (msac *MSAPIClient) UpdateDemandDescription(parentctx context.Context, demandID, description string) error {
	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		endpoint, err := msac.entityEndpoint("demand", demandID)
		if err != nil {
			return nil, err
		}

		reqBody, err := json.Marshal(struct {
			Description string `json:"description"`
		}{Description: description})
		if err != nil {
			return nil, fmt.Errorf("failed to marshal demand description: %w", err)
		}

		body, resp, err := msac.httpRequest(ctx, http.MethodPut, endpoint, apiKey, bytes.NewReader(reqBody))
		if err != nil {
			return nil, err
		}
		defer func() {
			if cerr := resp.Body.Close(); cerr != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", cerr))
			}
		}()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, msAPIError(resp.Status, body)
		}

		//nolint:nilnil // контракт: успешный ответ без тела
		return nil, nil
	}

	resCh := msac.workerpool.SubmitOther(job)
	select {
	case res := <-resCh:
		if res.Err != nil {
			return fmt.Errorf("UpdateDemandDescription failed: %w", res.Err)
		}

		return nil
	case <-parentctx.Done():
		return parentctx.Err()
	}
}

// retireOrderBody — тело создания вывода из оборота: дистанционная продажа
// (DISTANCE) на одну товарную группу маркировки, позиции с кодами.
type retireOrderBody struct {
	Organization    MSMetaRef            `json:"organization"`
	RetireOrderType string               `json:"retireOrderType"`
	TrackingType    string               `json:"trackingType"`
	Positions       []retirePositionBody `json:"positions"`
}

type retirePositionBody struct {
	Assortment    MSMetaRef        `json:"assortment"`
	Quantity      float64          `json:"quantity"`
	Price         int64            `json:"price"`
	Vat           int              `json:"vat"`
	VatEnabled    bool             `json:"vatEnabled"`
	TrackingCodes []MSTrackingCode `json:"trackingCodes"`
}

// CreateRetireOrder — создать вывод из оборота (POST /entity/retireorder) по
// товарной группе trackingType (GROCERY, SEAFOOD …): организация из
// конфигурации, тип DISTANCE, позиции — товар + количество + коды маркировки в
// формате cis. Возвращает номер документа (name, «00072») — он идёт в
// комментарий отгрузки и в сообщение складу. Без повторов: создание
// документа неидемпотентно.
func (msac *MSAPIClient) CreateRetireOrder(parentctx context.Context, trackingType string, positions []RetirePosition) (string, error) {
	body := retireOrderBody{
		Organization: MSMetaRef{Meta: Meta{
			Href:      msac.refHref("organization", msac.msConfig.Refs.OrgID),
			Type:      "organization",
			MediaType: MSApplicationJSON,
		}},
		RetireOrderType: "DISTANCE",
		TrackingType:    trackingType,
		Positions:       make([]retirePositionBody, 0, len(positions)),
	}
	for _, p := range positions {
		body.Positions = append(body.Positions, retirePositionBody{
			Assortment: MSMetaRef{Meta: Meta{
				Href:      msac.refHref("product", p.ProductID),
				Type:      "product",
				MediaType: MSApplicationJSON,
			}},
			Quantity:      p.Quantity,
			Price:         p.Price,
			Vat:           p.Vat,
			VatEnabled:    p.VatEnabled,
			TrackingCodes: cisCodes(p.Codes),
		})
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("failed to marshal retireorder: %w", err)
	}

	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		endpoint, err := msac.entityEndpoint("retireorder")
		if err != nil {
			return "", err
		}

		respBody, resp, err := msac.httpRequest(ctx, http.MethodPost, endpoint, apiKey, bytes.NewReader(payload))
		if err != nil {
			return "", err
		}
		defer func() {
			if cerr := resp.Body.Close(); cerr != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", cerr))
			}
		}()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", msAPIError(resp.Status, respBody)
		}

		var created struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(respBody, &created); err != nil {
			return "", fmt.Errorf("failed to unmarshal created retireorder: %w", err)
		}

		return created.Name, nil
	}

	resCh := msac.workerpool.SubmitWarehouseNoRetry(job)
	select {
	case res := <-resCh:
		if res.Err != nil {
			return "", fmt.Errorf("CreateRetireOrder failed: %w", res.Err)
		}
		name, ok := res.Value.(string)
		if !ok {
			return "", errors.New("CreateRetireOrder failed: unexpected value type")
		}

		return name, nil
	case <-parentctx.Done():
		return "", parentctx.Err()
	}
}
