package http

import (
	"context"
	"encoding/json"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"fmt"
	"log/slog"
	ccase "warehouseHelper/internal/collab/usecase"
	cucase "warehouseHelper/internal/complaints/usecase"
	cz2ucase "warehouseHelper/internal/cz2/usecase"
	ducecase "warehouseHelper/internal/daystate/usecase"
	discucase "warehouseHelper/internal/discounts/usecase"
	"warehouseHelper/internal/domain"
	gucase "warehouseHelper/internal/goods/usecase"
	iucase "warehouseHelper/internal/inventory/usecase"
	msucase "warehouseHelper/internal/msclient/usecase"
	msordersuc "warehouseHelper/internal/msorders/usecase"
	msu "warehouseHelper/internal/mssuppliers/usecase"
	nucase "warehouseHelper/internal/notifications/usecase"
	qucase "warehouseHelper/internal/qrcodes/usecase"
	rucase "warehouseHelper/internal/receiving/usecase"
	rgucase "warehouseHelper/internal/refgo/usecase"
	retucase "warehouseHelper/internal/returns/usecase"
	sucase "warehouseHelper/internal/stock/usecase"
	stockws "warehouseHelper/internal/stock/ws"
	tusecase "warehouseHelper/internal/tasks/usecase"
	"warehouseHelper/internal/tempdir"
	wucase "warehouseHelper/internal/wiki/usecase"
)

type Handler struct {
	syncUC       *msucase.SyncUseCase
	ordersUC     *msucase.OrdersUseCase
	exportUC     *rgucase.ExportToExcelUseCase
	pdfUC        *rgucase.ExportOrderPDFUseCase
	barcodeUC    *rgucase.ExportBarcodesToExcelUseCase
	refGoUC      *rgucase.RefGoCheckAgainstUseCase
	wikiUC       *wucase.WikiUseCase
	goodsUC      *gucase.GoodsUseCase
	dayStateUC   *ducecase.UseCase
	qrUC         *qucase.QRUseCase
	msUC         *msu.MSSuppliersUseCase
	stockUC      *sucase.StockUseCase
	stockHub     *stockws.Hub
	receiveUC    *rucase.BarcodeEditor
	receivingUC  *rucase.ReceivingUseCase
	complaintsUC *cucase.UseCase
	tasksUC      *tusecase.UseCase
	msOrdersUC   *msordersuc.UseCase
	msFormsUC    *msordersuc.FormsUseCase
	returnsUC    *retucase.UseCase

	// Модуль «Честный знак 2.0»: заказ по ссылке из МС → маркированные товары →
	// сканирование кодов маркировки → печать DataMatrix по номеру заказа.
	cz2UC *cz2ucase.UseCase

	// Модуль совместного сканирования: «комнаты», в которых одну приёмку
	// собирают с нескольких машин (хост + гости).
	collabUC *ccase.UseCase

	// Модуль инвентаризации: выбор вида (products.inventory_type), страница
	// сканирования внутренних кодов группы и создание документа в МС.
	inventoryUC *iucase.UseCase

	// Модуль расчёта скидок: страница «Скидки» (окно и очередь реестра) и
	// предпросмотр плана 14:00. Ёмкости приходят из конфига
	// (APP_DISCOUNT_WINDOW_CAP — окно сайта, APP_DISCOUNT_TELEGRAM_CAP — слот ТГ).
	discountsUC         *discucase.UseCase
	discountWindowCap   int
	discountTelegramCap int

	// Модуль «Поиск удалений»: скан аудита МойСклада на ручные удаления
	// позиций из заказов. Состояние задачи — только в памяти процесса.
	auditSearchUC auditSearchService

	// Модуль «Уведомления»: сообщения по расписанию в чаты склада и в личку.
	notifUC *nucase.UseCase
}

func NewHandler(syncUC *msucase.SyncUseCase, ordersUC *msucase.OrdersUseCase, exportUC *rgucase.ExportToExcelUseCase, pdfUC *rgucase.ExportOrderPDFUseCase, barcodeUC *rgucase.ExportBarcodesToExcelUseCase, refGoUC *rgucase.RefGoCheckAgainstUseCase, wikiUC *wucase.WikiUseCase, goodsUC *gucase.GoodsUseCase, dayStateUC *ducecase.UseCase, qrUC *qucase.QRUseCase, msUC *msu.MSSuppliersUseCase, stockUC *sucase.StockUseCase, stockHub *stockws.Hub, receiveUC *rucase.BarcodeEditor, receivingUC *rucase.ReceivingUseCase, complaintsUC *cucase.UseCase, tasksUC *tusecase.UseCase, msOrdersUC *msordersuc.UseCase, msFormsUC *msordersuc.FormsUseCase, returnsUC *retucase.UseCase, collabUC *ccase.UseCase, inventoryUC *iucase.UseCase, discountsUC *discucase.UseCase, cz2UC *cz2ucase.UseCase, auditSearchUC auditSearchService, notifUC *nucase.UseCase, discountWindowCap, discountTelegramCap int) *Handler {
	return &Handler{
		syncUC:       syncUC,
		ordersUC:     ordersUC,
		exportUC:     exportUC,
		pdfUC:        pdfUC,
		barcodeUC:    barcodeUC,
		refGoUC:      refGoUC,
		wikiUC:       wikiUC,
		goodsUC:      goodsUC,
		dayStateUC:   dayStateUC,
		qrUC:         qrUC,
		msUC:         msUC,
		stockUC:      stockUC,
		stockHub:     stockHub,
		receiveUC:    receiveUC,
		receivingUC:  receivingUC,
		complaintsUC: complaintsUC,
		tasksUC:      tasksUC,
		msOrdersUC:   msOrdersUC,
		msFormsUC:    msFormsUC,
		returnsUC:    returnsUC,
		collabUC:     collabUC,
		inventoryUC:  inventoryUC,

		cz2UC:               cz2UC,
		discountsUC:         discountsUC,
		discountWindowCap:   discountWindowCap,
		discountTelegramCap: discountTelegramCap,

		auditSearchUC: auditSearchUC,
		notifUC:       notifUC,
	}
}

func (h *Handler) Home(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)

		return
	}

	http.ServeFile(w, r, "../internal/delivery/web/templates/index.html")
}

func (h *Handler) Sync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}

	h.syncUC.SyncDeliverableOrders(r.Context())

	http.Redirect(w, r, "/orders", http.StatusSeeOther)
}

func (h *Handler) RefGoPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}

	http.ServeFile(w, r, "../internal/delivery/web/templates/refgo.html")
}

func (h *Handler) RefGoCheckAgainst(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if !h.refGoUC.Enabled() {
			http.Error(w, "Модуль сверки РефГо отключён: заполните его параметры в .env", http.StatusForbidden)

			return
		}

		http.ServeFile(w, r, "../internal/delivery/web/templates/refgo_checkagainst.html")

		return
	case http.MethodPost:
		// логика запуска сверки ниже
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}

	if !h.refGoUC.Enabled() {
		http.Error(w, "Модуль сверки РефГо отключён: заполните его параметры в .env", http.StatusForbidden)

		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 32<<20)

	err := r.ParseMultipartForm(32 << 20)
	if err != nil {
		http.Error(w, "Invalid form data: "+err.Error(), http.StatusBadRequest)

		return
	}

	file, _, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "File required: "+err.Error(), http.StatusBadRequest)

		return
	}
	defer func() { _ = file.Close() }()

	data, err := io.ReadAll(file)
	if err != nil {
		http.Error(w, "Failed to read file: "+err.Error(), http.StatusBadRequest)

		return
	}

	dateFrom := strings.TrimSpace(r.FormValue("dateFrom"))
	dateTo := strings.TrimSpace(r.FormValue("dateTo"))
	if dateFrom == "" || dateTo == "" {
		http.Error(w, "Date interval required", http.StatusBadRequest)

		return
	}

	result, err := h.refGoUC.Check(r.Context(), dateFrom, dateTo, data)
	if err != nil {
		slog.Error(fmt.Sprintf("RefGoCheckAgainst error: %v", err))
		http.Error(w, "Failed to run check: "+err.Error(), http.StatusInternalServerError)

		return
	}

	tmpl := template.Must(template.ParseFiles("../internal/delivery/web/templates/refgo_result.html", "../internal/delivery/web/templates/_nav.html"))

	err = tmpl.Execute(w, result)
	if err != nil {
		http.Error(w, "Failed to execute template: "+err.Error(), http.StatusInternalServerError)

		return
	}
}

func (h *Handler) Orders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}

	orders, err := h.ordersUC.GetAllOrders(r.Context())
	if err != nil {
		slog.Error(fmt.Sprintf("GetAllOrders error: %v", err)) // добавьте логирование
		http.Error(w, "Failed to load orders: "+err.Error(), http.StatusInternalServerError)

		return
	}

	slog.Info(fmt.Sprintf("Orders handler loaded %d orders", len(orders)))

	for _, o := range orders {
		slog.Error(fmt.Sprintf("Order %s errors: %v", o.GetName(), o.GetErrors()))
	}

	tmpl := template.Must(template.ParseFiles("../internal/delivery/web/templates/orders.html", "../internal/delivery/web/templates/_nav.html"))

	err = tmpl.Execute(w, orders)
	if err != nil {
		http.Error(w, "Failed to execute template: "+err.Error(), http.StatusInternalServerError)

		return
	}
}

// OrderFindPageData — данные для страницы поиска заказа по номеру.
type OrderFindPageData struct {
	MsNumber    string
	RefGoNumber string
	Order       *domain.InternalOrder
	Error       string
}

// orderFindTmpl — шаблон страницы поиска, парсится один раз при старте.
var orderFindTmpl = template.Must(template.ParseFiles("../internal/delivery/web/templates/order_find.html", "../internal/delivery/web/templates/_nav.html"))

// OrderFind — GET: страница поиска заказа (поддерживает ?msNumber= / ?refGoNumber=);
// POST: поиск по одному из номеров.
func (h *Handler) OrderFind(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}

	if r.Method == http.MethodPost {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "Invalid form data: "+err.Error(), http.StatusBadRequest)

			return
		}

		data := OrderFindPageData{
			MsNumber:    strings.TrimSpace(r.FormValue("msNumber")),
			RefGoNumber: strings.TrimSpace(r.FormValue("refGoNumber")),
		}

		h.searchOrder(r.Context(), &data)

		// PRG: после успешного поиска редиректим на GET с параметрами,
		// чтобы F5 не повторял POST.
		if data.Error == "" && data.Order != nil {
			target := "/order-find?" + orderFindQuery(data.MsNumber, data.RefGoNumber)
			http.Redirect(w, r, target, http.StatusSeeOther)

			return
		}

		h.renderOrderFindPage(w, data)

		return
	}

	data := OrderFindPageData{
		MsNumber:    strings.TrimSpace(r.URL.Query().Get("msNumber")),
		RefGoNumber: strings.TrimSpace(r.URL.Query().Get("refGoNumber")),
	}

	if data.MsNumber != "" || data.RefGoNumber != "" {
		h.searchOrder(r.Context(), &data)
	}

	h.renderOrderFindPage(w, data)
}

// orderFindQuery формирует query-строку с заполненным полем поиска.
func orderFindQuery(msNumber, refgoNumber string) string {
	if msNumber != "" {
		return "msNumber=" + url.QueryEscape(msNumber)
	}

	return "refGoNumber=" + url.QueryEscape(refgoNumber)
}

func (h *Handler) searchOrder(ctx context.Context, data *OrderFindPageData) {
	// Заполнено должно быть ровно одно поле.
	if (data.MsNumber == "") == (data.RefGoNumber == "") {
		data.Error = "Заполните одно из полей: «Номер в МС» или «Номер в РефГо»"

		return
	}

	var (
		order *domain.InternalOrder
		err   error
	)

	if data.MsNumber != "" {
		order, err = h.ordersUC.GetOrderByName(ctx, data.MsNumber)
	} else {
		order, err = h.ordersUC.GetOrderByRefGoNumber(ctx, data.RefGoNumber)
	}

	if err != nil {
		slog.Error(fmt.Sprintf("OrderFind search error: %v", err))
		data.Error = "Ошибка поиска заказа"

		return
	}

	if order == nil {
		data.Error = "Заказ не найден"

		return
	}

	data.Order = order
}

func (h *Handler) renderOrderFindPage(w http.ResponseWriter, data OrderFindPageData) {
	err := orderFindTmpl.Execute(w, data)
	if err != nil {
		slog.Error(fmt.Sprintf("OrderFind template error: %v", err))
	}
}

func (h *Handler) ExportToExcel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}

	summary, err := h.exportUC.ExportOrders(r.Context())
	if err != nil {
		http.Error(w, "Export failed: "+err.Error(), http.StatusInternalServerError)

		return
	}

	tmpl := template.Must(template.ParseFiles("../internal/delivery/web/templates/summary.html", "../internal/delivery/web/templates/_nav.html"))

	err = tmpl.Execute(w, summary)
	if err != nil {
		http.Error(w, "Failed to render summary: "+err.Error(), http.StatusInternalServerError)

		return
	}
}

func (h *Handler) UpdateOrders(w http.ResponseWriter, r *http.Request) {
	var dtos []UpdateOrderRequest

	err := json.NewDecoder(r.Body).Decode(&dtos)
	if err != nil {
		http.Error(w, "Invalid JSON: "+err.Error(), http.StatusBadRequest)

		return
	}

	domains := make([]*domain.InternalOrder, len(dtos))
	for i, dto := range dtos {
		domains[i] = ToDomainOrder(&dto)
	}

	err = h.ordersUC.UpdateOrders(r.Context(), domains)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}

	w.WriteHeader(http.StatusOK)
}

func (h *Handler) DownloadFile(w http.ResponseWriter, r *http.Request) {
	fileName := r.URL.Query().Get("file")
	if fileName == "" {
		http.Error(w, "File not specified", http.StatusBadRequest)

		return
	}

	name := filepath.Base(fileName)
	if name == "." || name == ".." || name == "/" || name == "" {
		http.Error(w, "Invalid file name", http.StatusBadRequest)

		return
	}

	filePath := filepath.Join(tempdir.Dir, name)

	_, err := os.Stat(filePath)
	if os.IsNotExist(err) {
		http.Error(w, "File not found", http.StatusNotFound)

		return
	}

	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(fileName)}))
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	http.ServeFile(w, r, filePath)
}

func (h *Handler) UpdateFromMS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}

	var req UpdateFromMSRequest

	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)

		return
	}

	if req.ID == "" {
		http.Error(w, "id is required", http.StatusBadRequest)

		return
	}

	err = h.ordersUC.UpdateOrderFromMS(r.Context(), req.ID)
	if err != nil {
		slog.Error(fmt.Sprintf("UpdateFromMS error: %v", err))
		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}

	w.WriteHeader(http.StatusOK)

	_, err = w.Write([]byte("OK"))
	if err != nil {
		slog.Error(fmt.Sprintf("Error writing response: %v", err))

		return
	}
}

func (h *Handler) PrintForm(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}

	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "id parameter required", http.StatusBadRequest)

		return
	}

	filePath, err := h.pdfUC.GetOrderPDF(r.Context(), id)
	if err != nil {
		slog.Error(fmt.Sprintf("Error getting PDF: %v", err))
		http.Error(w, "Failed to get PDF: "+err.Error(), http.StatusInternalServerError)

		return
	}

	w.Header().Set("Content-Disposition", "attachment; filename=order_form.pdf")
	w.Header().Set("Content-Type", "application/pdf")

	// Бланк лежит во временном каталоге (pdfexport пишет туда): собираем путь
	// из каталога и имени файла (gosec G703 — путь пришёл из запроса, filepath.Base
	// его обезвреживает).
	safePath := filepath.Join(tempdir.Dir, filepath.Base(filePath))
	slog.Info("order form pdf", "path", safePath)
	http.ServeFile(w, r, safePath)
}

func (h *Handler) PrintMultipleForms(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}

	var req PrintMultipleRequest

	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		http.Error(w, "Invalid JSON: "+err.Error(), http.StatusBadRequest)

		return
	}

	if len(req.IDs) == 0 {
		http.Error(w, "No ids provided", http.StatusBadRequest)

		return
	}

	filePath, skipped, err := h.pdfUC.GetMultipleOrdersPDF(r.Context(), req.IDs)
	if err != nil {
		slog.Error(fmt.Sprintf("Error merging PDFs: %v", err))
		http.Error(w, "Failed to merge PDFs: "+err.Error(), http.StatusInternalServerError)

		return
	}

	w.Header().Set("Content-Disposition", "attachment; filename=merged_forms.pdf")
	w.Header().Set("Content-Type", "application/pdf")

	// Не молча: бланки, которые МС не отдал, в файл не попали — оператор
	// узнаёт об этом из заголовка (страница показывает предупреждение).
	setSkippedOrdersHeader(w, skipped)

	http.ServeFile(w, r, filePath)
}

// skippedOrdersHeader — id заказов, бланки которых не удалось получить
// (через запятую). Клиент показывает их оператору: печать «что осталось»
// не должна выглядеть как полный комплект.
const skippedOrdersHeader = "X-Skipped-Orders"

// setSkippedOrdersHeader проставляет заголовок с пропущенными бланками.
func setSkippedOrdersHeader(w http.ResponseWriter, skipped []string) {
	if len(skipped) == 0 {
		return
	}

	w.Header().Set(skippedOrdersHeader, strings.Join(skipped, ","))
}

func (h *Handler) DeleteOrder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}

	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "id is required", http.StatusBadRequest)

		return
	}

	err := h.ordersUC.DeleteOrder(r.Context(), id)
	if err != nil {
		slog.Error(fmt.Sprintf("DeleteOrder error: %v", err))
		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}

	w.WriteHeader(http.StatusOK)
}

func (h *Handler) PrintBarcodes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}

	var req PrintMultipleRequest

	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		http.Error(w, "Invalid JSON: "+err.Error(), http.StatusBadRequest)

		return
	}

	if len(req.IDs) == 0 {
		http.Error(w, "No ids provided", http.StatusBadRequest)

		return
	}

	filePath, err := h.barcodeUC.GetMultipleOrdersBarcodes(r.Context(), req.IDs)
	if err != nil {
		slog.Error(fmt.Sprintf("Error exporting barcodes: %v", err))
		http.Error(w, "Failed to export barcodes: "+err.Error(), http.StatusInternalServerError)

		return
	}

	fileName := filepath.Base(filePath)
	w.Header().Set("Content-Disposition", "attachment; filename="+fileName)
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	http.ServeFile(w, r, filePath)
}
