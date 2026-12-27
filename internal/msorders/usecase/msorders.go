// Пакет usecase — сценарии раздела «Заказы» МойСклад (internal/msorders):
// поиск заказа покупателя по номеру для подбора. Своей схемы БД у модуля
// нет — данные живут в МС, usecase проксирует клиент и готовит строки
// для отображения (тримминг моментов до даты, заглушки пустых значений).
package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"warehouseHelper/internal/metrics"
	"warehouseHelper/internal/msclient/client"
)

const trackPkg = "msorders"

// dash — заглушка пустого значения в строке результата.
const dash = "—"

// ErrEmptyName — пустое поле поиска (после обрезки пробелов).
var ErrEmptyName = errors.New("введите номер заказа")

// OrderSearchClient — контракт поиска заказов в МойСклад, реализуется
// *client.MSAPIClient.
type OrderSearchClient interface {
	SearchCustomerOrdersByName(ctx context.Context, name string) ([]client.MSOrder, error)
	// FetchOrderAgentByHREF — имя контрагента по agent.meta.href строки.
	// МС игнорирует expand=agent при filter=name (проверено контрольными
	// запросами), поэтому имя дотягивается отдельным запросом на строку.
	FetchOrderAgentByHREF(ctx context.Context, o *client.MSOrder) (name, phone string, err error)
}

// OrderRow — строка результата поиска, готовая для показа в таблице:
// даты уже приведены к ДД.ММ.ГГГГ, пустые значения — «—».
// Href — полный href заказа из meta ответа (данные МС, не хранится в БД):
// заготовка для будущего перехода «внутрь» заказа.
type OrderRow struct {
	Name         string // номер заказа (name)
	Created      string // moment, ДД.ММ.ГГГГ
	AgentName    string // контрагент (agent.name при expand=agent)
	DeliveryDate string // deliveryPlannedMoment, ДД.ММ.ГГГГ
	Href         string // meta.href заказа
}

// UseCase — сценарии раздела «Заказы» МС: поиск заказа (страница «Подобрать»),
// детальная страница заказа для подбора и возврат в сроки при переподборе
// (сохранение вернувшихся кусков и ручное закрытие).
type UseCase struct {
	ms       OrderClient
	catalog  CatalogReader
	picker   StockPicker       // шов stock: списание сроков после успешного PUT
	acceptor StockAcceptor     // шов stock: приём остатков (возврат в сроки)
	notify   WarehouseNotifier // шов telegram: пересчёт сроков при ручном закрытии
	// journal — шов журнала подбора (своя таблица модуля order_picking): даты
	// выработки и срока годности подобранных единиц по строкам заказа. Без шва
	// подбор работает как раньше (журнал не пишется), ответ на /sroki недоступен.
	journal PickingJournal
	// chat — шов отправки ответа на команду /sroki в чат отправителя.
	chat ChatSender
	// common — шов отметки «{номер заказа} +» в общий чат после успешного
	// подбора (обе точки входа: «Подобрать заказ» и «В заказ нужно отложить»).
	common CommonNotifier
	// retention — срок хранения журнала (ретеншен по дате последней записи):
	// номер заказа повторяется каждый год, старые строки удаляются фоновой
	// задачей. Ноль — ретеншен не задан, строки не чистятся.
	retention time.Duration
	// weightStateID — id статуса «Вес подобран» (env MSAPI_WEIGHT_PICKED_STATE_ID):
	// ставится при любом акте подбора (Submit/SubmitManual/переподбор).
	// Пусто — статус не ставится (прод .env правит владелец руками).
	weightStateID string
}

// SetWeightPickedState — шов конфига: id статуса «Вес подобран». Ставится при
// сборке (di.go) до первого подбора; пусто — подбор не меняет статус заказа.
func (uc *UseCase) SetWeightPickedState(stateID string) {
	uc.weightStateID = stateID
}

// SetPickingJournal — шов журнала подбора (таблица order_picking). Ставится
// при сборке (di.go); без него подбор работает как раньше, журнал не пишется.
func (uc *UseCase) SetPickingJournal(j PickingJournal) {
	uc.journal = j
}

// SetChatSender — шов отправки ответа на команду /sroki в чат отправителя.
// Ставится при сборке (di.go); без него команда отвечает только в лог.
func (uc *UseCase) SetChatSender(s ChatSender) {
	uc.chat = s
}

// SetCommonNotifier — шов отметки «{номер заказа} +» в общий чат после
// успешного подбора. Ставится при сборке (di.go); без него отметка молчит.
func (uc *UseCase) SetCommonNotifier(n CommonNotifier) {
	uc.common = n
}

// SetShelfLifeRetention — срок хранения журнала подбора (из конфига, env
// PICKJOURNAL_RETENTION_DAYS). Ноль и меньше — строки не чистятся.
func (uc *UseCase) SetShelfLifeRetention(d time.Duration) {
	uc.retention = d
}

// NewUseCase создаёт сценарии с клиентом МС, каталогом склада (резолв
// внутренних кодов позиций) и швами складских операций: списание сроков
// подбора (picker), приём возврата в сроки (acceptor) и уведомления складу
// (notify). Швы складских операций необязательны: без них соответствующий
// сценарий возвращает понятную ошибку (паники нет).
func NewUseCase(ms OrderClient, catalog CatalogReader, picker StockPicker, acceptor StockAcceptor, notify WarehouseNotifier) *UseCase {
	return &UseCase{
		ms:       ms,
		catalog:  catalog,
		picker:   picker,
		acceptor: acceptor,
		notify:   notify,
	}
}

// Search ищет заказы по точному номеру (name). Пустое поле — ErrEmptyName;
// «ничего не найдено» — пустой слайс без ошибки.
func (uc *UseCase) Search(ctx context.Context, name string) ([]OrderRow, error) {
	done := metrics.Track(trackPkg, "Search")
	defer done()

	name = strings.TrimSpace(name)
	if name == "" {
		return nil, ErrEmptyName
	}

	orders, err := uc.ms.SearchCustomerOrdersByName(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("search orders: %w", err)
	}

	// Свежие сверху: МС не гарантирует порядок при фильтре по номеру.
	sortByMomentDesc(orders)

	rows := make([]OrderRow, 0, len(orders))
	for i := range orders {
		o := &orders[i]
		rows = append(rows, OrderRow{
			Name:         o.Name,
			Created:      shortDate(o.Moment),
			AgentName:    orDash(uc.agentName(ctx, o)),
			DeliveryDate: shortDate(o.DeliveryPlannedMoment),
			Href:         o.Meta.HREF,
		})
	}

	return rows, nil
}

// agentName возвращает имя контрагента заказа. Если имя не приехало в строке
// (expand=agent игнорируется МС при filter=name) — дотягивает по
// agent.meta.href отдельным запросом (воркерпул рейт-лимитит). Ошибка хопа
// не роняет поиск: клиент уже залогировал её, имя остаётся пустым — в строке
// таблицы будет «—» (вторичные данные, как barcodes на форме поставщика).
func (uc *UseCase) agentName(ctx context.Context, o *client.MSOrder) string {
	if name := strings.TrimSpace(o.Agent.Name); name != "" {
		return name
	}
	if o.Agent.Meta.HREF == "" {
		return ""
	}
	name, _, err := uc.ms.FetchOrderAgentByHREF(ctx, o)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(name)
}

// shortDate режет момент МС («2006-01-02 15:04:05.000») до даты ДД.ММ.ГГГГ.
// Пустая или непарсящаяся строка — «—».
func shortDate(msMoment string) string {
	datePart, _, _ := strings.Cut(msMoment, " ")
	if datePart == "" {
		return dash
	}
	t, err := time.Parse(time.DateOnly, datePart)
	if err != nil {
		return dash
	}
	return t.Format("02.01.2006")
}

// orDash возвращает «—» для пустой строки.
func orDash(s string) string {
	if s = strings.TrimSpace(s); s == "" {
		return dash
	}
	return s
}

// sortByMomentDesc упорядочивает заказы по дате создания (moment) по убыванию:
// свежие сверху. Момент МС — строка «2006-01-02 15:04:05.000», лексикографическое
// сравнение совпадает с хронологическим. Заказы без даты — в конец; равные
// моменты сохраняют порядок МС (стабильная сортировка).
func sortByMomentDesc(orders []client.MSOrder) {
	slices.SortStableFunc(orders, func(a, b client.MSOrder) int {
		x, y := a.Moment, b.Moment
		switch {
		case x == y:
			return 0 // равные — без перестановки
		case x == "":
			return 1 // без даты — в конец
		case y == "":
			return -1
		case x > y:
			return -1
		default:
			return 1
		}
	})
}
