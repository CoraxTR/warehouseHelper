package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"warehouseHelper/internal/cz2"
	"warehouseHelper/internal/domain"
	"warehouseHelper/internal/metrics"
	"warehouseHelper/internal/msclient/client"
)

// RetryCallbackPrefix — данные кнопки «Отгрузить повторно» под сообщением
// «нет кодов честного знака»: cz2retry:<uuid заказа>.
const RetryCallbackPrefix = "cz2retry:"

// AttachCallbackPrefix — данные кнопки «Прикрепил» под сообщением «Прикрепить
// вывод из ассортимента к отгрузке …»: cz2att:<uuid заказа>.
const AttachCallbackPrefix = "cz2att:"

// demandViewURL — отгрузка в веб-интерфейсе МойСклад (кнопка в сообщении).
const demandViewURL = "https://online.moysklad.ru/app/#demand/edit?id="

// WarehouseNotifier — сообщения в чат склада и правка своих сообщений.
type WarehouseNotifier interface {
	NotifyWarehouse(text string) error
	SendWarehouseButtons(ctx context.Context, text string, rows [][]domain.TGButton) (chatID, messageID int64, err error)
	AnswerCallback(ctx context.Context, callbackQueryID string) error
	DeleteMessage(ctx context.Context, chatID, messageID int64) error
}

// OrderShipmentClient — операции МойСклад, нужные для обеспечения отгрузки.
// Реализуется *client.MSAPIClient.
type OrderShipmentClient interface {
	FetchOrderShipmentState(ctx context.Context, id string) (*client.MSOrderShipmentState, error)
	FetchDemandNewTemplate(ctx context.Context, id string) (json.RawMessage, error)
	CreateDemand(ctx context.Context, template json.RawMessage) (*client.MSDemandRef, error)
	FetchDemandPositions(ctx context.Context, demandID string) ([]client.MSDemandPosition, error)
	SetDemandPositionTrackingCodes(ctx context.Context, demandID, positionID string, codes []string) error
	UpdateDemandDescription(ctx context.Context, demandID, description string) error
	CreateRetireOrder(ctx context.Context, trackingType string, positions []client.RetirePosition) (string, error)
}

// CZ2Marking — шов к модулю «Честный знак 2.0»: состояние маркировки заказа.
// Реализуется *cz2usecase.UseCase.
type CZ2Marking interface {
	MarkedOrderState(ctx context.Context, orderID string) (cz2.OrderCodes, error)
}

// ShipNoticeRepo — висящие в чате уведомления «нет кодов ЧЗ» по заказам
// (таблица cz2_ship_notices). Реализуется *postgres.PGClient.
type ShipNoticeRepo interface {
	SaveCZ2ShipNotice(ctx context.Context, n cz2.ShipNotice) error
	CZ2ShipNotice(ctx context.Context, orderID string) (notice cz2.ShipNotice, found bool, err error)
	DeleteCZ2ShipNotice(ctx context.Context, orderID string) error
}

// OrderShipmentEnsurer — гарантирует наличие корректной отгрузки у заказа.
// Отгрузок нет — создаёт её из шаблона заказа; сумма отгрузок не совпадает с
// суммой заказа — уведомляет склад (правка вручную). Для заказов с
// маркированными товарами («Честный знак 2.0»): без отсканированных кодов
// отгрузка не создаётся (в чат — ошибка с кнопкой «Отгрузить повторно»), а
// после создания отгрузки создаются выводы из оборота по товарным группам и
// в чат уходит сообщение «прикрепить вывод».
type OrderShipmentEnsurer struct {
	client   OrderShipmentClient
	notifier WarehouseNotifier
	marking  CZ2Marking
	notices  ShipNoticeRepo
	now      func() time.Time

	mu    sync.Mutex
	holds map[string]*orderHold
}

// orderHold — замок одного заказа: вызовы по одному заказу идут по очереди,
// разные заказы друг друга не ждут.
type orderHold struct {
	mu      sync.Mutex
	waiters int
}

// lockOrder — сериализация работы по заказу. Поводов запустить отгрузку два и
// больше (кнопка «Отгрузить повторно» и фон экспорта РефГо, двойной запуск
// экспорта), а проверка «отгрузки нет» и её создание — не атомарны: пока один
// вызов ждёт шаблон, второй читает то же «отгрузок нет» и создаёт свою. МС
// выдаёт двум отгрузкам один номер, и дальше уникальность name роняет правки
// комментария (случай 22.12.2026: две отгрузки 111c5940… и 10f880b4…, 412 на
// UpdateDemandDescription). Возвращает функцию освобождения.
func (uc *OrderShipmentEnsurer) lockOrder(id string) func() {
	uc.mu.Lock()
	hold, ok := uc.holds[id]
	if !ok {
		hold = &orderHold{}
		uc.holds[id] = hold
	}
	hold.waiters++
	uc.mu.Unlock()

	hold.mu.Lock()

	return func() {
		hold.mu.Unlock()

		uc.mu.Lock()
		hold.waiters--
		if hold.waiters == 0 {
			delete(uc.holds, id)
		}
		uc.mu.Unlock()
	}
}

func NewOrderShipmentEnsurer(client OrderShipmentClient, notifier WarehouseNotifier, marking CZ2Marking, notices ShipNoticeRepo) *OrderShipmentEnsurer {
	return &OrderShipmentEnsurer{
		client:   client,
		notifier: notifier,
		marking:  marking,
		notices:  notices,
		now:      time.Now,
		holds:    make(map[string]*orderHold),
	}
}

// EnsureOrderShipment проверяет состояние отгрузки заказа и, при
// необходимости, создаёт отгрузку или уведомляет склад о несоответствии.
// orderName и refgoNumber — номер заказа МС и номер РефГо (для сообщений).
// Вызовы по одному заказу идут по очереди (см. lockOrder): проверка состояния
// и создание отгрузки — не атомарны, и два одновременных повода создать
// отгрузку успевали каждый.
func (uc *OrderShipmentEnsurer) EnsureOrderShipment(ctx context.Context, id, orderName, refgoNumber string) error {
	done := metrics.Track(trackPkg, "EnsureOrderShipment")
	defer done()

	release := uc.lockOrder(id)
	defer release()

	state, err := uc.client.FetchOrderShipmentState(ctx, id)
	if err != nil {
		return fmt.Errorf("failed to fetch shipment state: %w", err)
	}

	oc, err := uc.marking.MarkedOrderState(ctx, id)
	if err != nil {
		return fmt.Errorf("маркировка заказа %s: %w", orderName, err)
	}

	// Маркированных товаров в заказе нет — обычный путь, как до ЧЗ 2.0.
	if len(oc.Order.Positions) == 0 {
		return uc.ensurePlain(ctx, id, state)
	}

	// Отсканированы не все штуки маркированных товаров — отгрузку не создаём.
	if !oc.Complete() {
		return uc.notifyMissingCodes(ctx, id, orderName, refgoNumber)
	}

	if err := uc.ensureMarkedShipment(ctx, id, orderName, state, oc); err != nil {
		return err
	}

	// Отгрузка в итоге получилась — убираем висевшее в чате уведомление.
	return uc.dropNotice(ctx, id)
}

// ensurePlain — заказ без маркировки: отгрузки нет — создаём; сумма не
// сходится — на ручную правку.
func (uc *OrderShipmentEnsurer) ensurePlain(ctx context.Context, id string, state *client.MSOrderShipmentState) error {
	if len(state.Demands) == 0 {
		_, err := uc.createDemand(ctx, id, state.Name, nil)

		return err
	}

	if state.ShippedSum != state.Sum {
		uc.notifyWarehouse(fmt.Sprintf("В заказе %s нужно поправить отгрузку", state.Name))
	}

	return nil
}

// ensureMarkedShipment — заказ с маркировкой, коды на все штуки есть: отгрузки
// нет — создаём с кодами; отгрузка уже есть — проверяем, стоят ли в ней коды.
func (uc *OrderShipmentEnsurer) ensureMarkedShipment(ctx context.Context, id, orderName string, state *client.MSOrderShipmentState, oc cz2.OrderCodes) error {
	codes := codesByProduct(oc.Codes)

	if len(state.Demands) == 0 {
		demand, err := uc.createDemand(ctx, id, orderName, codes)
		if err != nil {
			return err
		}

		return uc.finishMarkedShipment(ctx, id, orderName, demand.ID, oc)
	}

	return uc.ensureExistingDemand(ctx, id, orderName, state.Demands, oc, codes)
}

// ensureExistingDemand — отгрузка уже есть (не наша). Коды в ней стоят —
// складу «посмотреть вывод по отгрузке»; кодов нет — проставляем их в
// позиции и доделываем выводы, комментарий и сообщение складу.
func (uc *OrderShipmentEnsurer) ensureExistingDemand(ctx context.Context, orderID, orderName string, demands []client.MSDemandMeta, oc cz2.OrderCodes, codes map[string][]string) error {
	// Отгрузка заказа в нашем флоу одна (вторая — уже ручная правка), берём первую.
	demandID := hrefUUID(demands[0].Meta.HREF)

	positions, err := uc.client.FetchDemandPositions(ctx, demandID)
	if err != nil {
		return fmt.Errorf("позиции отгрузки %s: %w", demandID, err)
	}

	if demandHasCodes(positions) {
		uc.notifyLookRetire(ctx, orderName, demandID)

		return nil
	}

	for _, p := range positions {
		if cs := codes[p.ProductID()]; len(cs) > 0 {
			if err := uc.client.SetDemandPositionTrackingCodes(ctx, demandID, p.ID, cs); err != nil {
				return fmt.Errorf("коды в отгрузку %s: %w", demandID, err)
			}
		}
	}

	return uc.finishMarkedShipment(ctx, orderID, orderName, demandID, oc)
}

// demandHasCodes — в отгрузке уже проставлены коды маркировки.
func demandHasCodes(positions []client.MSDemandPosition) bool {
	for _, p := range positions {
		if len(p.TrackingCodes) > 0 {
			return true
		}
	}

	return false
}

// finishMarkedShipment — вторая половина отгрузки маркированного заказа:
// выводы из оборота по товарным группам, комментарий отгрузки и сообщение
// складу с кнопками.
func (uc *OrderShipmentEnsurer) finishMarkedShipment(ctx context.Context, orderID, orderName, demandID string, oc cz2.OrderCodes) error {
	retires, err := uc.createRetireOrders(ctx, oc, demandID)
	if err != nil {
		uc.notifyWarehouse(fmt.Sprintf("В заказе %s отгрузка создана, но выводы из ассортимента не созданы: %v", orderName, err))

		return err
	}

	if cerr := uc.client.UpdateDemandDescription(ctx, demandID, retireComment(retires, uc.now())); cerr != nil {
		slog.Error(fmt.Sprintf("комментарий отгрузки %s: %v", demandID, cerr))
	}

	uc.notifyAttachRetire(ctx, orderID, orderName, demandID)

	return nil
}

// createDemand — отгрузка из шаблона заказа; codesByProduct (uuid товара →
// cis-коды) вставляются в позиции шаблона (nil — отгрузка без маркировки).
func (uc *OrderShipmentEnsurer) createDemand(ctx context.Context, id, orderName string, codesByProduct map[string][]string) (*client.MSDemandRef, error) {
	template, err := uc.client.FetchDemandNewTemplate(ctx, id)
	if err != nil {
		uc.notifyCreateFailed(orderName, err)

		return nil, fmt.Errorf("failed to fetch demand template: %w", err)
	}

	template, err = client.AttachTrackingCodes(template, codesByProduct)
	if err != nil {
		return nil, err
	}

	demand, err := uc.client.CreateDemand(ctx, template)
	if err != nil {
		uc.notifyCreateFailed(orderName, err)

		return nil, fmt.Errorf("failed to create demand: %w", err)
	}

	return demand, nil
}

// retireDoc — созданный вывод из оборота: номер документа МС («00070»).
type retireDoc struct {
	Name string
}

// createRetireOrders создаёт по одному выводу из оборота на каждую товарную
// группу маркировки среди позиций заказа (бакалея — GROCERY, морепродукты/
// икра — SEAFOOD и т.д.: группы берутся из trackingType позиций). Порядок
// документов — порядок групп в заказе.
func (uc *OrderShipmentEnsurer) createRetireOrders(ctx context.Context, oc cz2.OrderCodes, demandID string) ([]retireDoc, error) {
	// Цена и НДС вывода — как в позиции отгрузки: без цены МС в выводе сам
	// ставит «БЕЗ НДС», поэтому переносим и цену (копейки), и ставку с признаком.
	positions, err := uc.client.FetchDemandPositions(ctx, demandID)
	if err != nil {
		return nil, fmt.Errorf("позиции отгрузки %s (цена и НДС вывода): %w", demandID, err)
	}
	demand := make(map[string]client.MSDemandPosition, len(positions))
	for _, p := range positions {
		demand[p.ProductID()] = p
	}

	codes := codesByProduct(oc.Codes)
	grouped := make(map[string][]client.RetirePosition)
	groups := make([]string, 0, len(oc.Order.Positions))

	for _, p := range oc.Order.Positions {
		cs := codes[p.ProductID]
		if len(cs) == 0 {
			continue
		}
		if _, ok := grouped[p.TrackingType]; !ok {
			groups = append(groups, p.TrackingType)
		}
		grouped[p.TrackingType] = append(grouped[p.TrackingType], client.RetirePosition{
			ProductID:  p.ProductID,
			Quantity:   float64(p.Qty),
			Codes:      cs,
			Price:      int64(math.Round(demand[p.ProductID].Price)),
			Vat:        demand[p.ProductID].Vat,
			VatEnabled: demand[p.ProductID].VatEnabled,
		})
	}

	docs := make([]retireDoc, 0, len(groups))
	for _, tt := range groups {
		name, err := uc.client.CreateRetireOrder(ctx, tt, grouped[tt])
		if err != nil {
			return docs, fmt.Errorf("вывод из оборота (%s): %w", tt, err)
		}
		docs = append(docs, retireDoc{Name: name})
	}

	return docs, nil
}

// retireComment — комментарий отгрузки: по строке на каждый вывод из
// ассортимента — «Вывод из ассортимента 00070 от 17.12.2026».
func retireComment(retires []retireDoc, now time.Time) string {
	lines := make([]string, 0, len(retires))
	for _, r := range retires {
		lines = append(lines, fmt.Sprintf("Вывод из ассортимента %s от %s", r.Name, now.Format("02.01.2006")))
	}

	return strings.Join(lines, "\n")
}

// codesByProduct — uuid товара → cis-коды (формат trackingCodes МС).
func codesByProduct(codes []cz2.Code) map[string][]string {
	out := make(map[string][]string, len(codes))
	for _, c := range codes {
		if cis := c.CIS(); cis != "" {
			out[c.ProductID] = append(out[c.ProductID], cis)
		}
	}

	return out
}

// hrefUUID — uuid из href сущности МС (последний сегмент).
func hrefUUID(href string) string {
	if i := strings.LastIndex(href, "/"); i >= 0 {
		return href[i+1:]
	}

	return href
}

// notifyMissingCodes — в чат склада: кодов ЧЗ не хватает, отгрузка не создана;
// под сообщением кнопка «Отгрузить повторно». Одно уведомление на заказ: пока
// оно висит в чате, повторные экспорты его не дублируют.
func (uc *OrderShipmentEnsurer) notifyMissingCodes(ctx context.Context, orderID, orderName, refgoNumber string) error {
	_, found, err := uc.notices.CZ2ShipNotice(ctx, orderID)
	if err != nil {
		return err
	}
	if found {
		return nil
	}

	text := fmt.Sprintf("В заказе %s (РефГо: %s - нет кодов честного знака)", orderName, refgoNumber)
	rows := [][]domain.TGButton{{{Text: "Отгрузить повторно", CallbackData: RetryCallbackPrefix + orderID}}}

	chatID, messageID, err := uc.notifier.SendWarehouseButtons(ctx, text, rows)
	if err != nil {
		return fmt.Errorf("сообщение о кодах ЧЗ: %w", err)
	}
	if messageID == 0 {
		return nil
	}

	return uc.notices.SaveCZ2ShipNotice(ctx, cz2.ShipNotice{
		OrderID:     orderID,
		OrderName:   orderName,
		RefgoNumber: refgoNumber,
		ChatID:      chatID,
		MessageID:   messageID,
	})
}

// notifyAttachRetire — в чат склада: прикрепить созданный вывод к отгрузке.
// Кнопки: открыть отгрузку в МС и «Прикрепил» (убирает сообщение).
func (uc *OrderShipmentEnsurer) notifyAttachRetire(ctx context.Context, orderID, orderName, demandID string) {
	text := fmt.Sprintf("Прикрепить вывод из ассортимента к отгрузке %s", orderName)
	rows := [][]domain.TGButton{{
		{Text: "Открыть отгрузку в МС", URL: demandViewURL + demandID},
		{Text: "Прикрепил", CallbackData: AttachCallbackPrefix + orderID},
	}}

	if _, _, err := uc.notifier.SendWarehouseButtons(ctx, text, rows); err != nil {
		slog.Error(fmt.Sprintf("сообщение «прикрепить вывод»: %v", err))
	}
}

// notifyLookRetire — отгрузка уже с кодами: складу — посмотреть вывод.
func (uc *OrderShipmentEnsurer) notifyLookRetire(ctx context.Context, orderName, demandID string) {
	text := fmt.Sprintf("Посмотреть вывод по отгрузке %s", orderName)
	rows := [][]domain.TGButton{{{Text: "Открыть отгрузку в МС", URL: demandViewURL + demandID}}}

	if _, _, err := uc.notifier.SendWarehouseButtons(ctx, text, rows); err != nil {
		slog.Error(fmt.Sprintf("сообщение «посмотреть вывод»: %v", err))
	}
}

// dropNotice — убрать висевшее в чате уведомление «нет кодов» (отгрузка
// получилась) вместе с сообщением.
func (uc *OrderShipmentEnsurer) dropNotice(ctx context.Context, orderID string) error {
	n, found, err := uc.notices.CZ2ShipNotice(ctx, orderID)
	if err != nil || !found {
		return err
	}

	if derr := uc.notifier.DeleteMessage(ctx, n.ChatID, n.MessageID); derr != nil {
		slog.Error(fmt.Sprintf("удаление сообщения о кодах ЧЗ: %v", derr))
	}

	return uc.notices.DeleteCZ2ShipNotice(ctx, orderID)
}

// HandleCZ2Retry — кнопка «Отгрузить повторно»: коды уже могли отсканировать —
// повторяем отгрузку заказа. Имя заказа и номер РефГо берём из уведомления.
func (uc *OrderShipmentEnsurer) HandleCZ2Retry(ctx context.Context, callbackQueryID string, chatID, messageID int64, orderID string) error {
	uc.answerCallback(ctx, callbackQueryID)

	n, found, err := uc.notices.CZ2ShipNotice(ctx, orderID)
	if err != nil {
		return err
	}
	if !found {
		// уведомление уже снято — сообщение устарело, убираем
		uc.deleteMessage(ctx, chatID, messageID)

		return nil
	}

	return uc.EnsureOrderShipment(ctx, orderID, n.OrderName, n.RefgoNumber)
}

// HandleCZ2Attached — кнопка «Прикрепил»: вывод привязан к отгрузке —
// сообщение из чата убираем.
func (uc *OrderShipmentEnsurer) HandleCZ2Attached(ctx context.Context, callbackQueryID string, chatID, messageID int64, orderID string) error {
	uc.answerCallback(ctx, callbackQueryID)

	if err := uc.notifier.DeleteMessage(ctx, chatID, messageID); err != nil {
		return fmt.Errorf("удаление сообщения: %w", err)
	}

	if orderID != "" {
		if err := uc.notices.DeleteCZ2ShipNotice(ctx, orderID); err != nil {
			slog.Error(fmt.Sprintf("удаление уведомления %s: %v", orderID, err))
		}
	}

	return nil
}

func (uc *OrderShipmentEnsurer) answerCallback(ctx context.Context, callbackQueryID string) {
	if err := uc.notifier.AnswerCallback(ctx, callbackQueryID); err != nil {
		slog.Error(fmt.Sprintf("ответ на нажатие кнопки: %v", err))
	}
}

func (uc *OrderShipmentEnsurer) deleteMessage(ctx context.Context, chatID, messageID int64) {
	if err := uc.notifier.DeleteMessage(ctx, chatID, messageID); err != nil {
		slog.Error(fmt.Sprintf("удаление сообщения: %v", err))
	}
}

// notifyCreateFailed шлёт в чат склада сообщение о неудаче создания отгрузки
// и, если МС вернул ошибку (errors[].error), добавляет её текст.
func (uc *OrderShipmentEnsurer) notifyCreateFailed(orderName string, cause error) {
	msg := fmt.Sprintf("Не удалось создать отгрузку в заказ: %s", orderName)

	var apiErr *client.MSAPIError
	if errors.As(cause, &apiErr) && len(apiErr.Errors) > 0 {
		msg += fmt.Sprintf(". Ошибка: %s", strings.Join(apiErr.Errors, "; "))
	}

	uc.notifyWarehouse(msg)
}

func (uc *OrderShipmentEnsurer) notifyWarehouse(text string) {
	if err := uc.notifier.NotifyWarehouse(text); err != nil {
		slog.Error(fmt.Sprintf("failed to notify warehouse: %v", err))
	}
}
