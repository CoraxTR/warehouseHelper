// Пакет cz2 — «Честный знак 2.0»: заводим заказ по ссылке из МойСклада
// (uuid в ссылке), находим в нём маркированные товары, отсканированные коды
// маркировки храним у себя, а по номеру заказа (name) печатаем GS1 DataMatrix
// с подписью товара.
package cz2

import (
	"errors"
	"time"
)

var (
	// ErrBadOrderLink — во вводе нет uuid заказа.
	ErrBadOrderLink = errors.New("не понял ссылку на заказ: нужен uuid из https://mskld.ru/ent/customerorder/<uuid>")
	// ErrEmptyOrderName — пустой номер заказа.
	ErrEmptyOrderName = errors.New("номер заказа не указан")
	// ErrOrderNotFound — в базе нет отсканированных кодов для этого номера.
	ErrOrderNotFound = errors.New("заказ не найден в базе: коды по нему ещё не заводили")
	// ErrOrderNameNotFound — в МойСкладе нет заказа с таким номером (name).
	ErrOrderNameNotFound = errors.New("в МойСкладе нет заказа с таким номером")
	// ErrBadCode — строка не похожа на код маркировки (нет AI 01/21).
	ErrBadCode = errors.New("не код маркировки")
	// ErrNoCodes — ни одного кода не передано на сохранение.
	ErrNoCodes = errors.New("ни одного кода для сохранения")
)

// MarkedPosition — маркированная позиция заказа: товар и сколько его штук
// (на каждую штуку сканируется свой код маркировки).
type MarkedPosition struct {
	ProductID    string
	Name         string
	Qty          int
	TrackingType string
}

// Order — заказ МойСклада, разобранный для страницы «Завести».
type Order struct {
	ID        string // uuid заказа
	Name      string // номер заказа (name в МС)
	Positions []MarkedPosition
}

// OrderCandidate — заказ МС, найденный по номеру (name): номер повторяется
// год от года, поэтому оператор выбирает нужный из списка.
type OrderCandidate struct {
	ID     string
	Name   string
	Moment string  // момент МС «2006-01-02 15:04:05.000»
	Sum    float64 // сумма в копейках
}

// Code — отсканированный код маркировки позиции заказа.
type Code struct {
	ProductID   string
	ProductName string
	Code        string
}

// SavedOrder — заказ, заведённый в базе модуля: uuid МС, номер и когда завели.
// Ключ — uuid: номер (name) в МС год от года повторяется, поэтому заказ 2026
// года «1» и заказ 2027 года «1» — разные строки.
type SavedOrder struct {
	ID      string // uuid заказа МС
	Name    string // номер заказа (name в МС)
	Created time.Time
}

// OrderCodesView — что показывает «Просмотреть» по номеру: открытый заказ (из
// всех с этим номером — последний заведённый), его коды и сколько ещё заказов
// в базе носят тот же номер (0 — номер в базе один).
type OrderCodesView struct {
	Order  SavedOrder
	Codes  []Code
	Others int
}

// StoredOrder — заказ, найденный в базе по номеру, вместе с его кодами:
// Total — сколько всего заказов в базе носят тот же номер (1 — номер один,
// 0 — заказа с таким номером нет).
type StoredOrder struct {
	Order SavedOrder
	Codes []Code
	Total int
}

// MissingPosition — маркированный товар заказа, на который не хватает
// отсканированных кодов (Need — штук по заказу, Have — кодов в базе).
type MissingPosition struct {
	ProductID string
	Name      string
	Need      int
	Have      int
}

// OrderCodes — состояние маркировки заказа для отгрузки: маркированные
// позиции из МС, отсканированные коды из базы и чего не хватает.
type OrderCodes struct {
	Order   Order
	Codes   []Code
	Missing []MissingPosition
}

// Complete — на каждую маркированную штуку заказа есть код.
func (o OrderCodes) Complete() bool { return len(o.Missing) == 0 }

// ShipNotice — уведомление «нет кодов честного знака» для заказа отгрузки
// РефГо: текст для повторной попытки (имя заказа и номер РефГо) и сообщение в
// чате, которое надо убрать, когда отгрузка получилась.
type ShipNotice struct {
	OrderID     string
	OrderName   string
	RefgoNumber string
	ChatID      int64
	MessageID   int64
}
