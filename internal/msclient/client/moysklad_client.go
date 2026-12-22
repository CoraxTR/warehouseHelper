package client

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"warehouseHelper/internal/config"
	"warehouseHelper/internal/domain"
	"warehouseHelper/internal/metrics"
	"warehouseHelper/internal/msclient/workerpool"
)

const msEncoding = "gzip"

type OrderCache interface {
	AddOrdersToCache(orders []*domain.InternalOrder)
	CheckOrderInCache(s string) bool
	RemoveFromCache(s string)
}

type MSAPIClient struct {
	workerpool *workerpool.MSWorkerPool
	msConfig   *config.MSConfig
	rgConfig   *config.RefGoConfig
	Cache      OrderCache
}

func NewMSAPIClient(c *config.Config, wp *workerpool.MSWorkerPool, cache OrderCache) *MSAPIClient {
	return &MSAPIClient{
		workerpool: wp,
		msConfig:   c.MSConfig,
		rgConfig:   c.RefGoConfig,
		Cache:      cache,
	}
}

// RemoveOrderFromCache удаляет заказ из кеша обработанных заказов.
func (msac *MSAPIClient) RemoveOrderFromCache(id string) {
	msac.Cache.RemoveFromCache(id)
}

func (msac *MSAPIClient) FetchOrderAgentByHREF(parentCtx context.Context, o *MSOrder) (name, phone string, err error) {
	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentCtx, 300*time.Second)
		defer cancel()

		body, resp, err := msac.httpRequest(ctx, http.MethodGet, o.Agent.Meta.HREF, apiKey, nil)
		if err != nil {
			return nil, err
		}

		defer func() {
			err = resp.Body.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", err))
			}
		}()

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("API returned %s", resp.Status)
		}

		agentInfo, err := unmarshalAgentInfo(body)
		if err != nil {
			return nil, err
		}

		return agentInfo, nil
	}

	resultCh := msac.workerpool.SubmitOther(job)

	select {
	case res := <-resultCh:
		if res.Err != nil {
			slog.Error(fmt.Sprintf("FetchOrderAgentByHREF failed: %v", res.Err))

			return "", "", res.Err
		}

		info, ok := res.Value.(*MSAgentInfo)
		if !ok {
			return "", "", errors.New("FetchOrderAgentByHREF failed: unexpected value type")
		}

		return info.Name, info.Phone, nil
	case <-parentCtx.Done():
		slog.Error(fmt.Sprintf("FetchOrderAgentByHREF timed out: %v", parentCtx.Err()))

		return "", "", nil
	}
}

// FetchOrderByID — лёгкий фетч заказа по id: только поля верхнего уровня
// (name, description, даты, адрес, shipmentAddressFull) + meta-ссылки agent
// и positions для последующих хопов. Без enrichOrder — агент и позиции
// тянутся отдельными запросами по href. Вместе с моделью возвращает сырое
// тело GET: оно уходит эхом в PUT при отправке подбора (msorders Submit).
func (msac *MSAPIClient) FetchOrderByID(parentctx context.Context, id string) (order *MSOrder, raw json.RawMessage, err error) {
	type orderFetch struct {
		order *MSOrder
		raw   json.RawMessage
	}

	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		endpoint, err := msac.entityEndpoint("customerorder", id)
		if err != nil {
			return nil, err
		}

		body, resp, err := msac.httpRequest(ctx, http.MethodGet, endpoint, apiKey, http.NoBody)
		if err != nil {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			default:
				return nil, err
			}
		}

		defer func() {
			err = resp.Body.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", err))
			}
		}()

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("API returned %s: %s", resp.Status, string(body))
		}

		var msOrder MSOrder
		if err := json.Unmarshal(body, &msOrder); err != nil {
			return nil, fmt.Errorf("failed to unmarshal order: %w", err)
		}
		// StateID — производное поле модели: id статуса достаёт клиент, между
		// слоями ходит id, не href (msorders гейтит смену статуса по текущему).
		msOrder.StateID = hrefID(msOrder.State.Meta.HREF)

		return &orderFetch{order: &msOrder, raw: json.RawMessage(body)}, nil
	}

	resCh := msac.workerpool.SubmitOther(job)

	select {
	case res := <-resCh:
		if res.Err != nil {
			return nil, nil, fmt.Errorf("FetchOrderByID failed: %w", res.Err)
		}

		fetch, ok := res.Value.(*orderFetch)
		if !ok {
			return nil, nil, errors.New("FetchOrderByID failed: unexpected value type")
		}

		return fetch.order, fetch.raw, nil
	case <-parentctx.Done():
		return nil, nil, parentctx.Err()
	}
}

// FetchOrderPositionsByHREF — позиции заказа с expand=assortment: имя и
// внутренний код (assortment.code) приезжают прямо в строке, хопы на каждую
// позицию не нужны. Ход проверен контрольным запросом на живом API.
// Вместе с моделями возвращает сырые JSON-строки (тот же порядок): они
// уходят эхом в PUT при отправке подбора (msorders Submit).
func (msac *MSAPIClient) FetchOrderPositionsByHREF(parentCtx context.Context, o *MSOrder) (positions []MSPosition, rawRows []json.RawMessage, err error) {
	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentCtx, 300*time.Second)
		defer cancel()

		positionsURL := o.MSPositions.Meta.HREF
		if u, err := url.Parse(positionsURL); err == nil {
			q := u.Query()
			q.Set("expand", "assortment")
			u.RawQuery = q.Encode()
			positionsURL = u.String()
		}

		body, resp, err := msac.httpRequest(ctx, http.MethodGet, positionsURL, apiKey, nil)
		if err != nil {
			select {
			case <-ctx.Done():
				slog.Error(fmt.Sprintf("FetchOrderPositionsByHREF timed out: %v", ctx.Err()))
			default:
				slog.Error(fmt.Sprintf("FetchOrderPositionsByHREF failed: %v", err))
			}

			return nil, err
		}

		defer func() {
			err = resp.Body.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", err))
			}
		}()

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("API returned %s", resp.Status)
		}

		rows, err := unmarshalPositionRows(body)
		if err != nil {
			return nil, err
		}

		return rows, nil
	}

	resultCh := msac.workerpool.SubmitOther(job)

	select {
	case res := <-resultCh:
		if res.Err != nil {
			return nil, nil, fmt.Errorf("FetchOrderPositionsByHREF failed: %w", res.Err)
		}

		fetch, ok := res.Value.(*msPositionsFetch)
		if !ok {
			return nil, nil, errors.New("FetchOrderPositionsByHREF failed: unexpected value type")
		}

		return fetch.positions, fetch.rawRows, nil
	case <-parentCtx.Done():
		slog.Error(fmt.Sprintf("FetchOrderPositionsByHREF timed out: %v", parentCtx.Err()))

		return nil, nil, parentCtx.Err()
	}
}

func (msac *MSAPIClient) FetchPositionSubInfoByHREF(parentctx context.Context, p MSPosition) (code string, weight float64, err error) {
	type positionSubInfo struct {
		Code   string
		Weight float64
	}

	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		body, resp, err := msac.httpRequest(ctx, http.MethodGet, p.Assortment.Meta.HREF, apiKey, http.NoBody)
		if err != nil {
			select {
			case <-ctx.Done():
				slog.Error(fmt.Sprintf("FetchPositionSubInfoByHREF timed out: %v", ctx.Err()))
			default:
				slog.Error(fmt.Sprintf("FetchPositionSubInfoByHREF failed: %v", err))
			}

			return nil, err
		}

		defer func() {
			err = resp.Body.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", err))
			}
		}()

		position, err := unmarshalPositionSubInfo(body)
		if err != nil {
			return nil, err
		}

		return &positionSubInfo{
			Code:   position.Code,
			Weight: position.Weight,
		}, nil
	}

	resultCh := msac.workerpool.SubmitOther(job)
	select {
	case res := <-resultCh:
		if res.Err != nil {
			return "", 0, res.Err
		}

		positionSubInfo, ok := res.Value.(*positionSubInfo)
		if !ok {
			slog.Error("FetchPositionSubInfoByHREF failed: unexpected value type")

			return "", 0, res.Err
		}

		return positionSubInfo.Code, positionSubInfo.Weight, nil
	case <-parentctx.Done():
		slog.Error(fmt.Sprintf("FetchPositionSubInfoByHREF timed out: %v", parentctx.Err()))

		return "", 0, nil
	}
}

func (msac *MSAPIClient) FetchDeliverableOrders(parentctx context.Context) ([]*MSOrder, error) {
	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		now := time.Now()
		tomorrow := now.AddDate(0, 0, 1)
		tomorrowStart := ">=" + tomorrow.Format(time.DateOnly) + " 00:00:00"
		dayAfterTomorrow := tomorrow.AddDate(0, 0, 1)
		dayAfterTomorrowEnd := "<=" + dayAfterTomorrow.Format(time.DateOnly) + " 23:59:59"

		baseURL, err := url.Parse(msac.msConfig.URLstart)
		if err != nil {
			slog.Error(fmt.Sprintf("FetchDeliverableOrders failed to parse baseURL: %v", err))

			return nil, err
		}

		baseURL.Path = path.Join(baseURL.Path, "customerorder")

		filterValue := fmt.Sprintf("deliveryPlannedMoment%s;deliveryPlannedMoment%s;state=%s",
			tomorrowStart, dayAfterTomorrowEnd, msac.refHref("customerorder/metadata/states", msac.msConfig.Refs.ReadystateID))

		slog.Info(fmt.Sprintln(tomorrowStart))
		slog.Info(fmt.Sprintln(dayAfterTomorrowEnd))

		q := baseURL.Query()
		q.Set("filter", filterValue)
		baseURL.RawQuery = q.Encode()

		body, resp, err := msac.httpRequest(ctx, http.MethodGet, baseURL.String(), apiKey, http.NoBody)
		if err != nil {
			select {
			case <-ctx.Done():
				slog.Error(fmt.Sprintf("FetchDeliverableOrders timed out: %v", ctx.Err()))
			default:
				slog.Error(fmt.Sprintf("FetchDeliverableOrders failed: %v", err))
			}

			return nil, err
		}

		defer func() {
			err = resp.Body.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", err))
			}
		}()

		unmFOR, err := unmarshalMSFetchOrdersResponse(body)
		if err != nil {
			slog.Info(fmt.Sprintln(err))

			return nil, err
		}

		slog.Info(fmt.Sprintf("FetchDeliverableOrders fetched %v orders", len(unmFOR.Rows)))

		newOrders := make([]*MSOrder, 0, len(unmFOR.Rows)/2)
		for _, o := range unmFOR.Rows {
			if !msac.Cache.CheckOrderInCache(o.ID) {
				newOrders = append(newOrders, &o)
			}
		}

		for _, o := range newOrders {
			slog.Info(fmt.Sprintf("Enriching order with ID: %s", o.Name))
			msac.enrichOrder(ctx, o)
		}

		return newOrders, nil
	}

	resCh := msac.workerpool.SubmitOther(job)
	select {
	case res := <-resCh:
		if res.Err != nil {
			slog.Error(fmt.Sprintf("FetchDeliverableOrders failed: %v", res.Err))

			return nil, res.Err
		}

		orders, ok := res.Value.([]*MSOrder)
		if !ok {
			slog.Error("FetchDeliverableOrders failed: unexpected value type")

			return nil, res.Err
		}

		return orders, nil
	case <-parentctx.Done():
		slog.Error(fmt.Sprintf("FetchDeliverableOrders timed out: %v", parentctx.Err()))

		return nil, nil
	}
}

func (msac *MSAPIClient) GetOrderByID(parentctx context.Context, id string) (*MSOrder, error) {
	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		endpoint, err := msac.entityEndpoint("customerorder", id)
		if err != nil {
			return nil, err
		}

		body, resp, err := msac.httpRequest(ctx, http.MethodGet, endpoint, apiKey, http.NoBody)
		if err != nil {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			default:
				return nil, err
			}
		}

		defer func() {
			err = resp.Body.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", err))
			}
		}()

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("API returned %s: %s", resp.Status, string(body))
		}

		var order MSOrder

		err = json.Unmarshal(body, &order)
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal order: %w", err)
		}

		err = unmarshalMSOrderAttributes(&order)
		if err != nil {
			return nil, err
		}

		msac.enrichOrder(ctx, &order)

		return &order, nil
	}

	resCh := msac.workerpool.SubmitOther(job)
	select {
	case res := <-resCh:
		if res.Err != nil {
			return nil, res.Err
		}

		order, ok := res.Value.(*MSOrder)
		if !ok {
			return nil, errors.New("unexpected value type")
		}

		return order, nil
	case <-parentctx.Done():
		return nil, parentctx.Err()
	}
}

type FullOrderUpdate struct {
	State      *State `json:"state,omitempty"`
	Attributes []any  `json:"attributes,omitempty"`
}

type Attribute struct {
	Meta  Meta   `json:"meta"`
	ID    string `json:"id"`
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value Value  `json:"value"`
}

type StringedAttribute struct {
	Meta  Meta   `json:"meta"`
	ID    string `json:"id"`
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

type Value struct {
	Meta Meta   `json:"meta"`
	Name string `json:"name"`
}

type State struct {
	Meta Meta `json:"meta"`
}

type Meta struct {
	Href      string `json:"href"`
	Type      string `json:"type"`
	MediaType string `json:"mediaType"`
}

func (msac *MSAPIClient) SetOrderAsShippedToRefGo(parentctx context.Context, id string) error {
	update := FullOrderUpdate{
		// Статус
		State: &State{
			Meta: Meta{
				Href:      msac.refHref("customerorder/metadata/states", msac.msConfig.Refs.ShipedstateID),
				Type:      "state",
				MediaType: MSApplicationJSON,
			},
		},
		// Атрибуты
		Attributes: []any{
			// 1. Вид продажи = "Прочие"
			Attribute{
				Meta: Meta{
					Href:      msac.refHref("customerorder/metadata/attributes", msac.msConfig.SellTypeID),
					Type:      MSAttributeMetaData,
					MediaType: MSApplicationJSON,
				},
				ID:   msac.msConfig.SellTypeID,
				Name: "Вид продажи",
				Type: MSCustomEntityType,
				Value: Value{
					Meta: Meta{
						Href:      msac.refHref("customentity/"+msac.msConfig.Refs.SellTypeOtherType, msac.msConfig.Refs.SellTypeOtherID),
						Type:      MSCustomEntityType,
						MediaType: MSApplicationJSON,
					},
					Name: "Прочие",
				},
			},
			// 3. Курьер = "РефГо"
			Attribute{
				Meta: Meta{
					Href:      msac.refHref("customerorder/metadata/attributes", msac.msConfig.CourierID),
					Type:      MSAttributeMetaData,
					MediaType: MSApplicationJSON,
				},
				ID:   msac.msConfig.CourierID,
				Name: "Курьер",
				Type: MSEmployeeType,
				Value: Value{
					Meta: Meta{
						Href:      msac.refHref("employee", msac.msConfig.Refs.RefGoCourierID),
						Type:      MSEmployeeType,
						MediaType: MSApplicationJSON,
					},
					Name: "РефГо",
				},
			},
		},
	}

	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		jsonBody, err := json.Marshal(update)
		if err != nil {
			return nil, err
		}

		endpoint, err := msac.entityEndpoint("customerorder", id)
		if err != nil {
			return nil, err
		}

		respBody, resp, err := msac.httpRequest(ctx, http.MethodPut, endpoint, apiKey, bytes.NewBuffer(jsonBody))
		if err != nil {
			return nil, fmt.Errorf("request failed: %w", err)
		}

		defer func() {
			err = resp.Body.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", err))
			}
		}()

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("API returned status %d: %s", resp.StatusCode, string(respBody))
		}

		return nil, err
	}

	resultCh := msac.workerpool.SubmitWarehouse(job)

	select {
	case res := <-resultCh:
		if res.Err != nil {
			return res.Err
		}
	case <-parentctx.Done():
		return parentctx.Err()
	}

	return nil
}

func (msac *MSAPIClient) SetRefGoNumberOnly(parentctx context.Context, id, refGoNumber string) error {
	update := struct {
		Attributes []StringedAttribute `json:"attributes"`
	}{
		Attributes: []StringedAttribute{
			{
				Meta: Meta{
					Href:      msac.refHref("customerorder/metadata/attributes", msac.msConfig.RefGoNumberID),
					Type:      MSAttributeMetaData,
					MediaType: MSApplicationJSON,
				},
				ID:    msac.msConfig.RefGoNumberID,
				Name:  "Номер в РЕФ",
				Type:  "string",
				Value: refGoNumber,
			},
		},
	}

	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		jsonBody, err := json.Marshal(update)
		if err != nil {
			return nil, err
		}

		endpoint, err := msac.entityEndpoint("customerorder", id)
		if err != nil {
			return nil, err
		}

		respBody, resp, err := msac.httpRequest(ctx, http.MethodPut, endpoint, apiKey, bytes.NewBuffer(jsonBody))
		if err != nil {
			return nil, fmt.Errorf("request failed: %w", err)
		}

		defer func() {
			err = resp.Body.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", err))
			}
		}()

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("API returned status %d: %s", resp.StatusCode, string(respBody))
		}

		return nil, err
	}

	resultCh := msac.workerpool.SubmitWarehouse(job)

	select {
	case res := <-resultCh:
		if res.Err != nil {
			return res.Err
		}
	case <-parentctx.Done():
		return parentctx.Err()
	}

	return nil
}

type PDFExportRequest struct {
	Template  exportTemplate `json:"template"`
	Extension string         `json:"extension"`
}

type exportTemplate struct {
	Meta Meta `json:"meta"`
}

func (msac *MSAPIClient) FetchOrderPDF(parentctx context.Context, id string) ([]byte, error) {
	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		endpoint, err := msac.entityEndpoint("customerorder", id)
		if err != nil {
			return nil, err
		}

		exportURL := endpoint + "/export/"

		reqBody := PDFExportRequest{
			Template: exportTemplate{
				Meta: Meta{
					Href:      msac.refHref("customtemplate", msac.msConfig.Refs.PrinttemplateID),
					Type:      "customtemplate",
					MediaType: MSApplicationJSON,
				},
			},
			Extension: "pdf",
		}

		jsonBody, err := json.Marshal(reqBody)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal request: %w", err)
		}

		body, resp, err := msac.httpRequest(ctx, http.MethodPost, exportURL, apiKey, bytes.NewReader(jsonBody))
		if err != nil {
			return nil, fmt.Errorf("request failed: %w", err)
		}

		defer func() {
			err = resp.Body.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", err))
			}
		}()

		if resp.StatusCode != http.StatusOK {
			// Типизированная ошибка (а не текст): retry-цикл печати бланков
			// отличает постоянные отказы МС (4xx) от временных.
			return nil, msAPIError(resp.Status, body)
		}

		return body, nil
	}

	resCh := msac.workerpool.SubmitOther(job)
	select {
	case res := <-resCh:
		if res.Err != nil {
			return nil, fmt.Errorf("FetchOrderPDF failed: %w", res.Err)
		}

		pdfData, ok := res.Value.([]byte)
		if !ok {
			return nil, errors.New("FetchOrderPDF failed: unexpected value type")
		}

		return pdfData, nil
	case <-parentctx.Done():
		slog.Info(fmt.Sprintf("FetchOrderPDF aborted: %v", parentctx.Err()))

		return nil, parentctx.Err()
	}
}

// MSAPIError — ошибка API МойСклад: HTTP-статус и тексты из errors[].error.
type MSAPIError struct {
	Status string
	Code   int    // HTTP-код ответа (0 — не разобран)
	Body   string // сырое тело ответа (обрезанное) — когда errors[] не разобрался
	Errors []string
}

func (e *MSAPIError) Error() string {
	switch {
	case len(e.Errors) > 0:
		return fmt.Sprintf("API returned %s: %s", e.Status, strings.Join(e.Errors, "; "))
	case e.Body != "":
		return fmt.Sprintf("API returned %s: %s", e.Status, e.Body)
	default:
		return fmt.Sprintf("API returned %s", e.Status)
	}
}

// Permanent — повтор запроса бессмысленен: МС отверг его сам (4xx, кроме 408 и
// 429 — эти как раз временные). 5xx и сетевые сбои — временные.
func (e *MSAPIError) Permanent() bool {
	if e.Code < 400 || e.Code >= 500 {
		return false
	}

	return e.Code != http.StatusRequestTimeout && e.Code != http.StatusTooManyRequests
}

// msErrorBodyLimit — сколько символов тела ответа оставлять в диагностике.
const msErrorBodyLimit = 300

// msAPIError формирует MSAPIError из тела ответа МС (errors[].error).
func msAPIError(status string, body []byte) *MSAPIError {
	var code int
	if fields := strings.Fields(status); len(fields) > 0 {
		code, _ = strconv.Atoi(fields[0])
	}

	e := &MSAPIError{Status: status, Code: code}
	e.Body = truncate(string(body), msErrorBodyLimit)

	var parsed struct {
		Errors []struct {
			Error string `json:"error"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil {
		for _, item := range parsed.Errors {
			if item.Error != "" {
				e.Errors = append(e.Errors, item.Error)
			}
		}
	}

	return e
}

// truncate обрезает строку до limit символов (для логов и диагностики).
func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}

	return s[:limit] + "…"
}

func (msac *MSAPIClient) httpRequest(ctx context.Context, method, url, apikey string, body io.Reader) ([]byte, *http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Authorization", msac.msConfig.AuthHeader+" "+apikey)
	req.Header.Set("Accept-Encoding", msEncoding)
	req.Header.Set("Content-Type", "application/json")

	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	endpoint := metrics.MSEndpoint(url)
	if err != nil {
		metrics.ObserveMSRequest(endpoint, "network_error", time.Since(start))
		return nil, nil, err
	}
	metrics.ObserveMSRequest(endpoint, strconv.Itoa(resp.StatusCode), time.Since(start))
	if resp.StatusCode == http.StatusTooManyRequests {
		metrics.ObserveMSRateLimited(endpoint)
		slog.Error("МойСклад вернул 429 (превышен лимит запросов) — риск бана API",
			"endpoint", endpoint,
			"status", resp.StatusCode,
		)
	}

	var reader io.Reader = resp.Body
	if resp.Header.Get("Content-Encoding") == msEncoding {
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			err = resp.Body.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", err))
			}

			return nil, nil, fmt.Errorf("failed to create gzip reader: %w", err)
		}

		defer func() {
			err = gz.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close gzip reader: %v", err))
			}
		}()

		reader = gz
	}

	bodyBytes, err := io.ReadAll(reader)
	if err != nil {
		err = resp.Body.Close()
		if err != nil {
			slog.Error(fmt.Sprintf("failed to close response body: %v", err))
		}

		return nil, nil, err
	}

	return bodyBytes, resp, nil
}

func (msac *MSAPIClient) enrichOrder(ctx context.Context, order *MSOrder) {
	name, phone, err := msac.FetchOrderAgentByHREF(ctx, order)
	if err != nil {
		slog.Error(fmt.Sprintf("failed to fetch agent for order %s: %v", order.ID, err))
	} else {
		order.AgentName = name
		order.AgentPhone = phone
	}

	positions, _, err := msac.FetchOrderPositionsByHREF(ctx, order)
	if err != nil {
		slog.Error(fmt.Sprintf("failed to fetch positions for order %s: %v", order.ID, err))

		return
	}

	order.PositionsWInfo = positions

	for i := range order.PositionsWInfo {
		code, weight, err := msac.FetchPositionSubInfoByHREF(ctx, order.PositionsWInfo[i])
		if err != nil {
			slog.Error(fmt.Sprintf("failed to fetch subinfo for position %v: %v", order.PositionsWInfo[i].Assortment.Meta.HREF, err))

			continue
		}

		order.PositionsWInfo[i].PositionCode = code
		order.PositionsWInfo[i].PositionWeight = weight
	}
}

// MSMetaRef — ссылка на сущность МойСклад (meta) в теле запроса.
type MSMetaRef struct {
	Meta Meta `json:"meta"`
}

// MSDemandMeta — ссылка на отгрузку (demand) заказа.
type MSDemandMeta struct {
	Meta MSMeta `json:"meta"`
}

// MSOrderShipmentState — «снимок» состояния отгрузки заказа: сумма заказа,
// сумма отгрузок и ссылки на отгрузки. Поле demands отсутствует в JSON,
// если отгрузок нет (nil в Go).
type MSOrderShipmentState struct {
	HREF       string         `json:"href"`
	Name       string         `json:"name"`
	Sum        float64        `json:"sum"`        // копейки
	ShippedSum float64        `json:"shippedSum"` // копейки; 0 = отгрузок нет
	Demands    []MSDemandMeta `json:"demands"`
}

// FetchOrderShipmentState — проверка состояния отгрузки заказа по href.
// Лёгкий запрос: без enrichOrder (агент/позиции/субинфо не тянутся).
func (msac *MSAPIClient) FetchOrderShipmentState(parentctx context.Context, id string) (*MSOrderShipmentState, error) {
	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		endpoint, err := msac.entityEndpoint("customerorder", id)
		if err != nil {
			return nil, err
		}

		body, resp, err := msac.httpRequest(ctx, http.MethodGet, endpoint, apiKey, http.NoBody)
		if err != nil {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			default:
				return nil, err
			}
		}

		defer func() {
			err = resp.Body.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", err))
			}
		}()

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("API returned %s: %s", resp.Status, string(body))
		}

		var state MSOrderShipmentState
		if err := json.Unmarshal(body, &state); err != nil {
			return nil, fmt.Errorf("failed to unmarshal order shipment state: %w", err)
		}

		return &state, nil
	}

	resCh := msac.workerpool.SubmitOther(job)

	select {
	case res := <-resCh:
		if res.Err != nil {
			return nil, fmt.Errorf("FetchOrderShipmentState failed: %w", res.Err)
		}

		state, ok := res.Value.(*MSOrderShipmentState)
		if !ok {
			return nil, errors.New("FetchOrderShipmentState failed: unexpected value type")
		}

		return state, nil
	case <-parentctx.Done():
		return nil, parentctx.Err()
	}
}

// demandNewRequest — тело запроса шаблона отгрузки (PUT /entity/demand/new).
type demandNewRequest struct {
	CustomerOrder MSMetaRef `json:"customerOrder"`
}

// FetchDemandNewTemplate — получение шаблона создания отгрузки для заказа
// (PUT /entity/demand/new с ссылкой на заказ). Возвращает тело шаблона
// как есть — оно отправляется в CreateDemand без изменений.
// ВАЖНО: эндпоинт принимает только PUT (POST → 404 «Неопознанный путь»).
func (msac *MSAPIClient) FetchDemandNewTemplate(parentctx context.Context, id string) (json.RawMessage, error) {
	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		// PUT /entity/demand/new — эндпоинт шаблона отгрузки.
		endpoint, err := msac.entityEndpoint("demand", "new")
		if err != nil {
			return nil, err
		}

		// href заказа, на который создаётся отгрузка (идёт в теле шаблона).
		orderHref, err := msac.entityEndpoint("customerorder", id)
		if err != nil {
			return nil, err
		}

		reqBody, err := json.Marshal(demandNewRequest{
			CustomerOrder: MSMetaRef{
				Meta: Meta{
					Href:      orderHref,
					Type:      "customerorder",
					MediaType: MSApplicationJSON,
				},
			},
		})
		if err != nil {
			return nil, fmt.Errorf("failed to marshal demand template request: %w", err)
		}

		body, resp, err := msac.httpRequest(ctx, http.MethodPut, endpoint, apiKey, bytes.NewReader(reqBody))
		if err != nil {
			return nil, err
		}

		defer func() {
			err = resp.Body.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", err))
			}
		}()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, msAPIError(resp.Status, body)
		}

		return json.RawMessage(body), nil
	}

	resCh := msac.workerpool.SubmitOther(job)

	select {
	case res := <-resCh:
		if res.Err != nil {
			return nil, fmt.Errorf("FetchDemandNewTemplate failed: %w", res.Err)
		}

		template, ok := res.Value.(json.RawMessage)
		if !ok {
			return nil, errors.New("FetchDemandNewTemplate failed: unexpected value type")
		}

		return template, nil
	case <-parentctx.Done():
		return nil, parentctx.Err()
	}
}

// demandCreateMu — создание отгрузок идёт по одной на всё приложение. Номер
// отгрузки задаёт МС сквозной нумерацией, и два одновременных POST по РАЗНЫМ
// заказам МС нумерует одинаково: 22.12.2026 так появились две отгрузки с одним
// номером (решение владельца). Очередь по заказу в EnsureOrderShipment лечит
// только дубли внутри заказа, здесь — общий случай.
var demandCreateMu sync.Mutex

// CreateDemand — создание отгрузки (POST /entity/demand) из шаблона,
// полученного через FetchDemandNewTemplate. Шаблон отправляется как есть.
// Возвращает id и номер созданной отгрузки (для комментария и кнопки в МС).
func (msac *MSAPIClient) CreateDemand(parentctx context.Context, template json.RawMessage) (*MSDemandRef, error) {
	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		endpoint, err := msac.entityEndpoint("demand")
		if err != nil {
			return nil, err
		}

		body, resp, err := msac.httpRequest(ctx, http.MethodPost, endpoint, apiKey, bytes.NewReader(template))
		if err != nil {
			return nil, err
		}

		defer func() {
			err = resp.Body.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", err))
			}
		}()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, msAPIError(resp.Status, body)
		}

		var ref MSDemandRef
		if err := json.Unmarshal(body, &ref); err != nil {
			return nil, fmt.Errorf("failed to unmarshal created demand: %w", err)
		}

		return &ref, nil
	}

	// Замок берём ДО отправки и держим до ответа МС: пока предыдущая отгрузка
	// не получила свой номер, следующая не уходит в POST.
	demandCreateMu.Lock()
	defer demandCreateMu.Unlock()

	// БЕЗ повторов (NoRetry): POST создания отгрузки неидемпотентен. При 5xx или
	// таймауте МС мог успеть создать demand и потерять ответ — повтор создаст
	// вторую отгрузку в учёте, а разбирать дубли оператору вручную. Лучше
	// вернуть ошибку наверх: оператор видит её в UI и решает сам.
	resCh := msac.workerpool.SubmitOtherNoRetry(job)

	select {
	case res := <-resCh:
		if res.Err != nil {
			return nil, fmt.Errorf("CreateDemand failed: %w", res.Err)
		}
		ref, ok := res.Value.(*MSDemandRef)
		if !ok {
			return nil, errors.New("CreateDemand failed: unexpected value type")
		}

		return ref, nil
	case <-parentctx.Done():
		return nil, parentctx.Err()
	}
}

// UpdateCustomerOrder — PUT entity/customerorder/{id} сырым телом (полный
// ответ GET заказа с заменённым positions — эхо-обновление, семантика
// полной замены позиций проверена на живом API 07.09.2026: строки с id
// обновляются, без id создаются, отсутствующие удаляются). Не-2xx →
// MSAPIError с текстом errors[] (показывается оператору).
func (msac *MSAPIClient) UpdateCustomerOrder(parentctx context.Context, id string, body json.RawMessage) error {
	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		endpoint, err := msac.entityEndpoint("customerorder", id)
		if err != nil {
			return nil, err
		}

		respBody, resp, err := msac.httpRequest(ctx, http.MethodPut, endpoint, apiKey, bytes.NewReader(body))
		if err != nil {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			default:
				return nil, err
			}
		}

		defer func() {
			err = resp.Body.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", err))
			}
		}()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, msAPIError(resp.Status, respBody)
		}

		//nolint:nilnil // контракт: успешный ответ без возврата тела
		return nil, nil
	}

	// Правки заказов — строго под ключами склада (SubmitWarehouse): все наши
	// изменения customerorder в аудите МС должны быть помечены складским uid,
	// чтобы наблюдатель аудита (модуль returns) отличал их от ручных правок.
	resCh := msac.workerpool.SubmitWarehouse(job)

	select {
	case res := <-resCh:
		if res.Err != nil {
			return fmt.Errorf("UpdateCustomerOrder failed: %w", res.Err)
		}

		return nil
	case <-parentctx.Done():
		return parentctx.Err()
	}
}

// UpdateCustomerOrderState — тот же PUT заказа, но с добавленным статусом:
// в тело (полный ответ GET с заменёнными positions) добавляется state =
// customerorder/metadata/states/{stateID}. Пустой stateID — обычный PUT без
// смены статуса. href собирается только здесь: слои выше передают id
// (href'ы не пересекают границы слоёв, см. AGENTS.md).
func (msac *MSAPIClient) UpdateCustomerOrderState(parentctx context.Context, id string, body json.RawMessage, stateID string) error {
	if stateID == "" {
		return msac.UpdateCustomerOrder(parentctx, id, body)
	}

	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return fmt.Errorf("update order %s: state: %w", id, err)
	}
	doc["state"] = map[string]any{
		"meta": map[string]any{
			"href":      msac.refHref("customerorder/metadata/states", stateID),
			"type":      "state",
			"mediaType": MSApplicationJSON,
		},
		"id": stateID,
	}
	patched, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("update order %s: state: %w", id, err)
	}

	return msac.UpdateCustomerOrder(parentctx, id, patched)
}

// entityEndpoint — URL эндпоинта МойСклад: URLstart (заканчивается на /entity/)
// + <parts...>. Сущность добавлять НЕ нужно: она уже в URLstart (см. .env.example).
// refHref собирает href сущности МС из пути и id: URLstart + path + id.
// Ошибка парсинга URLstart невозможна (конфиг валидируется при старте),
// поэтому при сбое возвращается пустая строка.
func (msac *MSAPIClient) refHref(entityPath, id string) string {
	href, err := msac.entityEndpoint(entityPath, id)
	if err != nil {
		return ""
	}

	return href
}

func (msac *MSAPIClient) entityEndpoint(parts ...string) (string, error) {
	base, err := url.Parse(msac.msConfig.URLstart)
	if err != nil {
		return "", fmt.Errorf("failed to parse MS API base URL: %w", err)
	}

	base.Path = path.Join(append([]string{base.Path}, parts...)...)

	return base.String(), nil
}

// profitPageLimit — размер страницы при пагинации отчёта прибыльности.
const profitPageLimit = 1000

// FetchProfitTurnover — продажи по товарам за период из отчёта прибыльности
// (GET /report/profit/byproduct). Строки ответа — по товарам с продажами за
// [from, to] (период в строке отсутствует: interval не разбивает на подпериоды,
// проверено на живом API). Пагинация по offset (паттерн FetchProductFolders).
// Фильтр: пачка товаров (ProductIDs) или группа (ProductFolderHref); ни один не
// задан — все товары (тяжело: 237+ строк на месяц, точечные запросы — дефолт).
// Рейт-лимит — воркерпул (SubmitOther), напрямую к МС не ходим.
func (msac *MSAPIClient) FetchProfitTurnover(parentctx context.Context, from, to time.Time, interval string, filter ProfitFilter) ([]ProfitRow, error) {
	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		var rows []ProfitRow

		for offset := 0; ; offset += profitPageLimit {
			// Отмена контекста между страницами: не тратим запрос, если родитель уже отменил.
			if err := parentctx.Err(); err != nil {
				return nil, err
			}

			endpoint, err := msac.profitReportEndpoint(interval, from, to, filter, offset, profitPageLimit)
			if err != nil {
				return nil, err
			}

			body, resp, err := msac.httpRequest(ctx, http.MethodGet, endpoint, apiKey, http.NoBody)
			if err != nil {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				default:
					return nil, err
				}
			}

			err = resp.Body.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", err))
			}

			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return nil, msAPIError(resp.Status, body)
			}

			var report ProfitReport
			if err := json.Unmarshal(body, &report); err != nil {
				return nil, fmt.Errorf("failed to unmarshal profit report: %w", err)
			}

			rows = append(rows, report.Rows...)

			if offset+profitPageLimit >= report.Meta.Size {
				break
			}
		}

		return rows, nil
	}

	resCh := msac.workerpool.SubmitOther(job)

	select {
	case res := <-resCh:
		if res.Err != nil {
			return nil, fmt.Errorf("FetchProfitTurnover failed: %w", res.Err)
		}

		rows, ok := res.Value.([]ProfitRow)
		if !ok {
			return nil, errors.New("FetchProfitTurnover failed: unexpected value type")
		}

		return rows, nil
	case <-parentctx.Done():
		return nil, parentctx.Err()
	}
}

// profitReportEndpoint — URL отчёта прибыльности за период с фильтром и пагинацией.
// URLstart заканчивается на /entity/ — для отчёта сегмент заменяется на /report/.
// Фильтр собирается полными href'ами (filter принимает href, НЕ id — проверено).
func (msac *MSAPIClient) profitReportEndpoint(interval string, from, to time.Time, filter ProfitFilter, offset, limit int) (string, error) {
	base, err := url.Parse(msac.msConfig.URLstart)
	if err != nil {
		return "", fmt.Errorf("failed to parse MS API base URL: %w", err)
	}

	base.Path = strings.Replace(base.Path, "/entity/", "/report/", 1) + "profit/byproduct"

	q := base.Query()
	q.Set("interval", interval)
	q.Set("momentFrom", from.Format(time.DateTime))
	q.Set("momentTo", to.Format(time.DateTime))

	switch {
	case len(filter.ProductIDs) > 0:
		parts := make([]string, 0, len(filter.ProductIDs))
		for _, id := range filter.ProductIDs {
			parts = append(parts, "product="+msac.refHref("product", id))
		}
		q.Set("filter", strings.Join(parts, ";"))
	case filter.ProductFolderID != "":
		q.Set("filter", "productFolder="+msac.refHref("productfolder", filter.ProductFolderID))
	default:
		// Без фильтра — весь каталог (только для полной заливки).
	}

	q.Set("limit", strconv.Itoa(limit))
	q.Set("offset", strconv.Itoa(offset))
	base.RawQuery = q.Encode()

	return base.String(), nil
}

// productFolderPageLimit — размер страницы при пагинации папок товаров.
const productFolderPageLimit = 1000

// FetchProductFolders — получение всех папок товаров МойСклад
// (GET /entity/productfolder). Пагинация по offset: запросы повторяются
// с шагом limit=1000, пока не получены все meta.size папок.
func (msac *MSAPIClient) FetchProductFolders(parentctx context.Context) ([]MSProductFolder, error) {
	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		var folders []MSProductFolder

		for offset := 0; ; offset += productFolderPageLimit {
			// Отмена контекста между страницами: не тратим запрос, если родитель уже отменил.
			if err := parentctx.Err(); err != nil {
				return nil, err
			}

			endpoint, err := msac.productFolderListEndpoint(offset, productFolderPageLimit)
			if err != nil {
				return nil, err
			}

			body, resp, err := msac.httpRequest(ctx, http.MethodGet, endpoint, apiKey, http.NoBody)
			if err != nil {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				default:
					return nil, err
				}
			}

			err = resp.Body.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", err))
			}

			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return nil, msAPIError(resp.Status, body)
			}

			var list MSProductFolderList
			if err := json.Unmarshal(body, &list); err != nil {
				return nil, fmt.Errorf("failed to unmarshal product folders: %w", err)
			}

			folders = append(folders, list.Rows...)

			if offset+productFolderPageLimit >= list.Meta.Size {
				break
			}
		}

		return folders, nil
	}

	resCh := msac.workerpool.SubmitOther(job)

	select {
	case res := <-resCh:
		if res.Err != nil {
			return nil, fmt.Errorf("FetchProductFolders failed: %w", res.Err)
		}

		folders, ok := res.Value.([]MSProductFolder)
		if !ok {
			return nil, errors.New("FetchProductFolders failed: unexpected value type")
		}

		return folders, nil
	case <-parentctx.Done():
		return nil, parentctx.Err()
	}
}

// productFolderListEndpoint — URL списка папок товаров с пагинацией.
// Query-строка добавляется после entityEndpoint: path.Join не переваривает '?'.
func (msac *MSAPIClient) productFolderListEndpoint(offset, limit int) (string, error) {
	endpoint, err := msac.entityEndpoint("productfolder")
	if err != nil {
		return "", err
	}

	u, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("failed to parse product folder endpoint: %w", err)
	}

	q := u.Query()
	q.Set("limit", strconv.Itoa(limit))
	q.Set("offset", strconv.Itoa(offset))
	u.RawQuery = q.Encode()

	return u.String(), nil
}

// FetchCounterpartyName — получение названия контрагента МойСклад
// (GET /entity/counterparty/{id}). Используется справочником поставщиков
// при сохранении: имя всегда берётся из МС, а не из формы.
func (msac *MSAPIClient) FetchCounterpartyName(parentctx context.Context, id string) (string, error) {
	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 30*time.Second)
		defer cancel()

		endpoint, err := msac.entityEndpoint("counterparty", id)
		if err != nil {
			return nil, err
		}

		body, resp, err := msac.httpRequest(ctx, http.MethodGet, endpoint, apiKey, http.NoBody)
		if err != nil {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			default:
				return nil, err
			}
		}

		err = resp.Body.Close()
		if err != nil {
			slog.Error(fmt.Sprintf("failed to close response body: %v", err))
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, msAPIError(resp.Status, body)
		}

		var c MSCounterparty
		if err := json.Unmarshal(body, &c); err != nil {
			return nil, fmt.Errorf("failed to unmarshal counterparty: %w", err)
		}

		return c.Name, nil
	}

	resCh := msac.workerpool.SubmitOther(job)

	select {
	case res := <-resCh:
		if res.Err != nil {
			return "", fmt.Errorf("FetchCounterpartyName failed: %w", res.Err)
		}

		name, ok := res.Value.(string)
		if !ok {
			return "", errors.New("FetchCounterpartyName failed: unexpected value type")
		}

		return name, nil
	case <-parentctx.Done():
		return "", parentctx.Err()
	}
}

// SearchCustomerOrdersByName — поиск заказов покупателей по точному имени
// (GET /entity/customerorder?filter=name=<имя>&expand=agent). expand=agent —
// чтобы имя контрагента приехало прямо в строке (без expand agent — только
// meta-ссылка, имя пришлось бы дотягивать отдельным запросом на каждую
// строку). Возвращаются строки списка как есть, без enrichOrder и кэша:
// поля верхнего уровня + agent.name. Пагинация не нужна — точное имя даёт
// 0..несколько заказов, дефолтного лимита МС (100) достаточно.
func (msac *MSAPIClient) SearchCustomerOrdersByName(parentctx context.Context, name string) ([]MSOrder, error) {
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("SearchCustomerOrdersByName: пустое имя заказа")
	}

	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 30*time.Second)
		defer cancel()

		baseURL, err := url.Parse(msac.msConfig.URLstart)
		if err != nil {
			return nil, err
		}
		baseURL.Path = path.Join(baseURL.Path, "customerorder")

		q := baseURL.Query()
		q.Set("filter", "name="+name)
		q.Set("expand", "agent")
		baseURL.RawQuery = q.Encode()

		body, resp, err := msac.httpRequest(ctx, http.MethodGet, baseURL.String(), apiKey, http.NoBody)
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

		// Атрибуты строк здесь НЕ разбираем: unmarshalMSOrderAttributes падает
		// на типах вне {string, customentity, employee} (long/double/boolean/
		// time и т.п.), а поиск по имени возвращает произвольные заказы из
		// всей базы — разбор атрибутов ломает выдачу. Поиску атрибуты не
		// нужны (только поля верхнего уровня + agent.name), поэтому — лёгкий
		// разбор rows.
		var list struct {
			Rows []MSOrder `json:"rows"`
		}
		if err := json.Unmarshal(body, &list); err != nil {
			return nil, err
		}

		return list.Rows, nil
	}

	resCh := msac.workerpool.SubmitOther(job)
	select {
	case res := <-resCh:
		if res.Err != nil {
			slog.Error(fmt.Sprintf("SearchCustomerOrdersByName failed: %v", res.Err))

			return nil, fmt.Errorf("SearchCustomerOrdersByName failed: %w", res.Err)
		}

		rows, ok := res.Value.([]MSOrder)
		if !ok {
			return nil, errors.New("SearchCustomerOrdersByName failed: unexpected value type")
		}

		return rows, nil
	case <-parentctx.Done():
		return nil, parentctx.Err()
	}
}

// productPageLimit — размер страницы при пагинации товаров.
const productPageLimit = 1000

// FetchProductsByPathName — товары папки МойСклад по её полному пути
// (GET /entity/product?filter=pathName=<путь>). Пагинация по offset,
// как в FetchProductFolders.
func (msac *MSAPIClient) FetchProductsByPathName(parentctx context.Context, pathName string) ([]MSProduct, error) {
	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 300*time.Second)
		defer cancel()

		var products []MSProduct

		for offset := 0; ; offset += productPageLimit {
			if err := parentctx.Err(); err != nil {
				return nil, err
			}

			endpoint, err := msac.productListEndpoint(pathName, offset, productPageLimit)
			if err != nil {
				return nil, err
			}

			body, resp, err := msac.httpRequest(ctx, http.MethodGet, endpoint, apiKey, http.NoBody)
			if err != nil {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				default:
					return nil, err
				}
			}

			err = resp.Body.Close()
			if err != nil {
				slog.Error(fmt.Sprintf("failed to close response body: %v", err))
			}

			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return nil, msAPIError(resp.Status, body)
			}

			var list MSProductList
			if err := json.Unmarshal(body, &list); err != nil {
				return nil, fmt.Errorf("failed to unmarshal products: %w", err)
			}

			products = append(products, list.Rows...)

			if offset+productPageLimit >= list.Meta.Size {
				break
			}
		}

		return products, nil
	}

	resCh := msac.workerpool.SubmitOther(job)

	select {
	case res := <-resCh:
		if res.Err != nil {
			return nil, fmt.Errorf("FetchProductsByPathName failed: %w", res.Err)
		}

		products, ok := res.Value.([]MSProduct)
		if !ok {
			return nil, errors.New("FetchProductsByPathName failed: unexpected value type")
		}

		return products, nil
	case <-parentctx.Done():
		return nil, parentctx.Err()
	}
}

// productListEndpoint — URL списка товаров папки с фильтром pathName
// и пагинацией.
func (msac *MSAPIClient) productListEndpoint(pathName string, offset, limit int) (string, error) {
	endpoint, err := msac.entityEndpoint("product")
	if err != nil {
		return "", err
	}

	u, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("failed to parse product endpoint: %w", err)
	}

	q := u.Query()
	if pathName != "" {
		q.Set("filter", "pathName="+pathName)
	}
	q.Set("limit", strconv.Itoa(limit))
	q.Set("offset", strconv.Itoa(offset))
	u.RawQuery = q.Encode()

	return u.String(), nil
}

// FetchUOMName — название единицы измерения по href из uom.meta.href товара
// (GET /entity/uom/{id}). id вытаскивается из href.
func (msac *MSAPIClient) FetchUOMName(parentctx context.Context, href string) (string, error) {
	u, err := url.Parse(href)
	if err != nil {
		return "", fmt.Errorf("FetchUOMName: failed to parse uom href: %w", err)
	}
	id := path.Base(u.Path)
	if id == "" || id == "/" {
		return "", errors.New("FetchUOMName: empty uom id in href " + href)
	}

	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 30*time.Second)
		defer cancel()

		endpoint, err := msac.entityEndpoint("uom", id)
		if err != nil {
			return nil, err
		}

		body, resp, err := msac.httpRequest(ctx, http.MethodGet, endpoint, apiKey, http.NoBody)
		if err != nil {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			default:
				return nil, err
			}
		}

		err = resp.Body.Close()
		if err != nil {
			slog.Error(fmt.Sprintf("failed to close response body: %v", err))
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, msAPIError(resp.Status, body)
		}

		var uom MSUOM
		if err := json.Unmarshal(body, &uom); err != nil {
			return nil, fmt.Errorf("failed to unmarshal uom: %w", err)
		}

		return uom.Name, nil
	}

	resCh := msac.workerpool.SubmitOther(job)

	select {
	case res := <-resCh:
		if res.Err != nil {
			return "", fmt.Errorf("FetchUOMName failed: %w", res.Err)
		}

		name, ok := res.Value.(string)
		if !ok {
			return "", errors.New("FetchUOMName failed: unexpected value type")
		}

		return name, nil
	case <-parentctx.Done():
		return "", parentctx.Err()
	}
}

// FetchProductByID — товар МойСклад по id (GET /entity/product/{id}).
// Используется для ресинка конкретной позиции каталога.
func (msac *MSAPIClient) FetchProductByID(parentctx context.Context, id string) (MSProduct, error) {
	job := func(apiKey string) (any, error) {
		ctx, cancel := context.WithTimeout(parentctx, 30*time.Second)
		defer cancel()

		endpoint, err := msac.entityEndpoint("product", id)
		if err != nil {
			return nil, err
		}

		body, resp, err := msac.httpRequest(ctx, http.MethodGet, endpoint, apiKey, http.NoBody)
		if err != nil {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			default:
				return nil, err
			}
		}

		err = resp.Body.Close()
		if err != nil {
			slog.Error(fmt.Sprintf("failed to close response body: %v", err))
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, msAPIError(resp.Status, body)
		}

		var product MSProduct
		if err := json.Unmarshal(body, &product); err != nil {
			return nil, fmt.Errorf("failed to unmarshal product: %w", err)
		}

		return product, nil
	}

	resCh := msac.workerpool.SubmitOther(job)

	select {
	case res := <-resCh:
		if res.Err != nil {
			return MSProduct{}, fmt.Errorf("FetchProductByID failed: %w", res.Err)
		}

		product, ok := res.Value.(MSProduct)
		if !ok {
			return MSProduct{}, errors.New("FetchProductByID failed: unexpected value type")
		}

		return product, nil
	case <-parentctx.Done():
		return MSProduct{}, parentctx.Err()
	}
}
