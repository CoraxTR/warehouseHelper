package http

import (
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"warehouseHelper/internal/cz2"
	"warehouseHelper/internal/cz2/marking"
)

// Шаблоны модуля «Честный знак 2.0» парсятся один раз при старте (правило
// проекта: не парсить шаблон на каждый запрос).
var (
	cz2HubTmpl   = template.Must(template.ParseFiles("../internal/delivery/web/templates/cz2.html", "../internal/delivery/web/templates/_nav.html"))
	cz2AddTmpl   = template.Must(template.ParseFiles("../internal/delivery/web/templates/cz2_add.html", "../internal/delivery/web/templates/_nav.html"))
	cz2OrderTmpl = template.Must(template.ParseFiles("../internal/delivery/web/templates/cz2_order.html", "../internal/delivery/web/templates/_nav.html"))
	cz2ViewTmpl  = template.Must(template.ParseFiles("../internal/delivery/web/templates/cz2_view.html", "../internal/delivery/web/templates/_nav.html"))
	cz2CodesTmpl = template.Must(template.ParseFiles("../internal/delivery/web/templates/cz2_codes.html", "../internal/delivery/web/templates/_nav.html"))
)

// Cz2AddPageData — страница «Завести»: поле ссылки на заказ.
type Cz2AddPageData struct {
	Order string // что ввёл оператор (чтобы не набирать заново при ошибке)
	Error string
}

// Cz2Row — строка таблицы заказа: одна штука товара = своё поле штрих-кода.
// Товар печатается один раз (First + RowSpan) на все свои штуки.
type Cz2Row struct {
	ProductID   string
	ProductName string
	First       bool
	RowSpan     int
}

// Cz2OrderPageData — страница заказа: маркированные товары и поля кодов.
type Cz2OrderPageData struct {
	Order  cz2.Order
	Rows   []Cz2Row
	Values []string // что уже отсканировано (после ошибки сохранения)
	Error  string
}

// Cz2ViewPageData — форма поиска по номеру заказа.
type Cz2ViewPageData struct {
	Number string
	Error  string
}

// Cz2Card — код маркировки для «Просмотреть»: DataMatrix + подпись товара.
type Cz2Card struct {
	ProductName string
	Code        string
	DataURI     template.URL // data:image/png;base64,…
	Error       string
}

// Cz2CodesPageData — результат «Просмотреть»: знаки заказа.
type Cz2CodesPageData struct {
	OrderName string
	Cards     []Cz2Card
	Saved     int
}

// CZ2Page — главная страница модуля «Честный знак 2.0»: кнопки
// «Просмотреть» и «Завести».
func (h *Handler) CZ2Page(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}
	if err := cz2HubTmpl.Execute(w, nil); err != nil {
		slog.Info(fmt.Sprintf("cz2: render hub: %v", err))
	}
}

// CZ2Add — «Завести»: без параметра — форма ввода ссылки на заказ, с
// параметром order — страница заказа с таблицей «Товар | Штрих-код».
func (h *Handler) CZ2Add(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}
	raw := strings.TrimSpace(r.URL.Query().Get("order"))
	if raw == "" {
		h.renderCZ2Add(w, Cz2AddPageData{})

		return
	}
	h.renderCZ2OrderPage(w, r, raw, nil, "")
}

// CZ2Save — POST отсканированных кодов заказа: сохраняем в базу и
// переходим на «Просмотреть» этого заказа (там уже символы для сканирования).
func (h *Handler) CZ2Save(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Некорректная форма", http.StatusBadRequest)

		return
	}
	orderID := strings.TrimSpace(r.FormValue("order_id"))
	orderName := strings.TrimSpace(r.FormValue("order_name"))
	rows, err := strconv.Atoi(r.FormValue("rows"))
	if err != nil || rows < 0 || rows > 5000 {
		http.Error(w, "Некорректное число строк", http.StatusBadRequest)

		return
	}

	codes := make([]cz2.Code, 0, rows)
	for i := range rows {
		codes = append(codes, cz2.Code{
			ProductID:   r.FormValue(fmt.Sprintf("pid_%d", i)),
			ProductName: r.FormValue(fmt.Sprintf("pname_%d", i)),
			Code:        r.FormValue(fmt.Sprintf("code_%d", i)),
		})
	}

	saved, err := h.cz2UC.SaveCodes(r.Context(), orderID, orderName, codes)
	if err != nil {
		// Назад на страницу заказа: товары перечитываем из МС, а введённые
		// коды возвращаем в поля — оператору не надо сканировать заново.
		values := make([]string, len(codes))
		for i, c := range codes {
			values[i] = strings.TrimSpace(c.Code)
		}
		h.renderCZ2OrderPage(w, r, orderID, values, cz2ErrorText(err))

		return
	}

	http.Redirect(w, r,
		"/cz2/view?number="+url.QueryEscape(orderName)+"&saved="+strconv.Itoa(saved),
		http.StatusSeeOther)
}

// CZ2View — «Просмотреть»: без параметра — форма номера заказа, с параметром
// number — коды заказа в виде DataMatrix с подписью товара.
func (h *Handler) CZ2View(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)

		return
	}
	number := strings.TrimSpace(r.URL.Query().Get("number"))
	if number == "" {
		h.renderCZ2View(w, Cz2ViewPageData{})
		return
	}
	name, codes, err := h.cz2UC.OrderCodes(r.Context(), number)
	if err != nil {
		h.renderCZ2View(w, Cz2ViewPageData{Number: number, Error: cz2ErrorText(err)})
		return
	}

	cards := make([]Cz2Card, 0, len(codes))
	for _, c := range codes {
		card := Cz2Card{ProductName: c.ProductName, Code: c.Code}
		png, err := marking.EncodePNG(c.Code)
		if err != nil {
			card.Error = "Символ не собран: " + err.Error()
		} else {
			card.DataURI = template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(png)) //nolint:gosec // data-URI из PNG нашего энкодера
		}
		cards = append(cards, card)
	}

	saved, _ := strconv.Atoi(r.URL.Query().Get("saved"))
	h.renderCZ2Codes(w, Cz2CodesPageData{OrderName: name, Cards: cards, Saved: saved})
}

// renderCZ2OrderPage — страница заказа: тянет заказ из МС (маркированные
// товары), разворачивает штуки в строки и отдаёт шаблон. prefill — значения
// полей штрих-кода (возврат после ошибки сохранения).
func (h *Handler) renderCZ2OrderPage(w http.ResponseWriter, r *http.Request, rawLink string, prefill []string, errMsg string) {
	link := rawLink
	if fixed, changed := marking.FixLayout(link); changed {
		link = fixed // страховка от русской раскладки: JS на странице тоже переводит
	}
	order, err := h.cz2UC.MarkedOrder(r.Context(), link)
	if err != nil {
		h.renderCZ2Add(w, Cz2AddPageData{Order: rawLink, Error: cz2ErrorText(err)})

		return
	}

	rows := make([]Cz2Row, 0, len(order.Positions))
	for _, p := range order.Positions {
		for i := 0; i < p.Qty; i++ {
			rows = append(rows, Cz2Row{
				ProductID:   p.ProductID,
				ProductName: p.Name,
				First:       i == 0,
				RowSpan:     p.Qty,
			})
		}
	}
	values := make([]string, len(rows))
	if len(prefill) == len(rows) {
		copy(values, prefill)
	}

	data := Cz2OrderPageData{Order: *order, Rows: rows, Values: values, Error: errMsg}
	if err := cz2OrderTmpl.Execute(w, data); err != nil {
		slog.Info(fmt.Sprintf("cz2: render order page: %v", err))
	}
}

func (h *Handler) renderCZ2Add(w http.ResponseWriter, data Cz2AddPageData) {
	if err := cz2AddTmpl.Execute(w, data); err != nil {
		slog.Info(fmt.Sprintf("cz2: render add form: %v", err))
	}
}

func (h *Handler) renderCZ2View(w http.ResponseWriter, data Cz2ViewPageData) {
	if err := cz2ViewTmpl.Execute(w, data); err != nil {
		slog.Info(fmt.Sprintf("cz2: render view form: %v", err))
	}
}

func (h *Handler) renderCZ2Codes(w http.ResponseWriter, data Cz2CodesPageData) {
	if err := cz2CodesTmpl.Execute(w, data); err != nil {
		slog.Info(fmt.Sprintf("cz2: render codes page: %v", err))
	}
}

// cz2ErrorText — человеческий текст ошибки для страниц модуля.
func cz2ErrorText(err error) string {
	switch {
	case errors.Is(err, cz2.ErrBadOrderLink):
		return "Не понял ссылку: нужна ссылка вида https://mskld.ru/ent/customerorder/<uuid> или сам uuid заказа."
	case errors.Is(err, cz2.ErrBadCode):
		return "Строка не похожа на код маркировки (нужны AI 01 и 21): " + err.Error()
	case errors.Is(err, cz2.ErrNoCodes):
		return "Ни один код не отсканирован — сохранять нечего."
	case errors.Is(err, cz2.ErrEmptyOrderName):
		return "Номер заказа не указан."
	case errors.Is(err, cz2.ErrOrderNotFound):
		return "По этому номеру в базе ничего нет: заказ ещё не заводили."
	}

	return "Ошибка: " + err.Error()
}
