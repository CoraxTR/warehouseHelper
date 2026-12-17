package client

import (
	"encoding/json"
	"strings"
	"time"
)

const (
	MSCustomEntityType  = "customentity"
	MSEmployeeType      = "employee"
	MSApplicationJSON   = "application/json"
	MSAttributeMetaData = "attributemetadata"
)

type MSFetchOrdersResponse struct {
	Meta struct {
		Size int `json:"size"`
	} `json:"meta"`
	Rows []MSOrder `json:"rows"`
}

// MSProductFolder — папка товаров МойСклад (entity/productfolder).
// Для построения дерева нужны id (идентификатор папки), name и pathName
// (полный путь предков через "/"; пустая строка — папка верхнего уровня).
type MSProductFolder struct {
	Meta struct {
		Href string `json:"href"`
	} `json:"meta"`
	ID       string `json:"id"`
	Name     string `json:"name"`
	PathName string `json:"pathName"`
}

// MSProductFolderList — ответ /entity/productfolder. Пагинация по offset/limit,
// всего папок — meta.size.
type MSProductFolderList struct {
	Meta struct {
		Size   int `json:"size"`
		Limit  int `json:"limit"`
		Offset int `json:"offset"`
	} `json:"meta"`
	Rows []MSProductFolder `json:"rows"`
}

type MSMeta struct {
	Size int    `json:"size"`
	HREF string `json:"href"`
	Type string `json:"type"`
}

type MSAgent struct {
	Meta MSMeta `json:"meta"`
	// Name приезжает только при expand=agent: в обычных списках agent —
	// краткая meta-ссылка без имени.
	Name string `json:"name"`
}

// MSState — статус заказа (state). Имя приезжает только при expand=state;
// без него это краткая meta-ссылка (id статуса — последний сегмент href).
// Тот же тип — строки справочника customerorder/metadata/states.
type MSState struct {
	Meta MSMeta `json:"meta"`
	Name string `json:"name"`
}

type MSAgentInfo struct {
	Name  string `json:"name"`
	Phone string `json:"phone"`
}

type MSAttributes struct {
	Name  string          `json:"name"`
	Type  string          `json:"type"`
	Value json.RawMessage `json:"value"`
}

type MSPositions struct {
	Meta MSMeta       `json:"meta"`
	Rows []MSPosition `json:"rows"`
}

type MSPosition struct {
	Meta struct {
		HREF string `json:"href"`
	} `json:"meta"`
	ID       string  `json:"id"`
	Quantity float64 `json:"quantity"`
	// Price float64 in copecks
	Price   float64 `json:"price"`
	Reserve float64 `json:"reserve"`
	// Assortment — товар позиции. Полные name/code приезжают только при
	// expand=assortment; без него — краткая meta-ссылка.
	Assortment   MSAssortment `json:"assortment"`
	PositionType string       `json:"type"`

	PositionCode   string  `json:"-"`
	PositionWeight float64 `json:"-"`
}

// MSAssortment — товар (product/variant) позиции заказа.
type MSAssortment struct {
	Meta MSMeta `json:"meta"`
	Code string `json:"code"`
	Name string `json:"name"`
	// TrackingType — тип маркировки товара («Честный знак»): GROCERY, SEAFOOD…
	// NOT_TRACKED — товар не маркируется (значение МС по умолчанию).
	TrackingType string `json:"trackingType"`
}

type PositionSubInfo struct {
	Code   string  `json:"code"`
	Weight float64 `json:"weight"`
}

type MSOrder struct {
	ID                    string         `json:"id"`
	HREF                  string         `json:"href"`
	Meta                  MSMeta         `json:"meta"`
	Name                  string         `json:"name"`
	Moment                string         `json:"moment"`
	Sum                   float64        `json:"sum"`
	Agent                 MSAgent        `json:"agent"`
	Attributes            []MSAttributes `json:"attributes"`
	Description           string         `json:"description"`
	MSPositions           MSPositions    `json:"positions"`
	State                 MSState        `json:"state"`
	DeliveryPlannedMoment string         `json:"deliveryPlannedMoment"`
	ShipmentAddress       string         `json:"shipmentAddress"`
	ShipmentAddressFull   MSAddressFull  `json:"shipmentAddressFull"`

	AttributesMap map[string]any `json:"-"`
	AgentName     string         `json:"-"`
	AgentPhone    string         `json:"-"`
	RefGoZone     string         `json:"-"`
	// StateID — id статуса (последний сегмент state.meta.href), заполняет
	// клиент при разборе заказа (список или одиночный GET по id): между слоями
	// ходит id, не href.
	StateID        string       `json:"-"`
	PositionsWInfo []MSPosition `json:"-"`
}

// MSAddressFull — полный адрес доставки заказа (shipmentAddressFull),
// объект; приходит заполненным только когда адрес введён в справочнике
// адресов. addInfo — адрес текстом (часто дублирует shipmentAddress),
// comment — доп. указания курьеру (этаж/квартира и т.п.).
type MSAddressFull struct {
	AddInfo string `json:"addInfo"`
	Comment string `json:"comment"`
}

func (o *MSOrder) SetAgentNameAndPhone(s1, s2 string) {
	o.AgentName = s1
	o.AgentPhone = s2
}

func (o *MSOrder) SuitableForDelivery() bool {
	dayAftertomorrow := time.Now().AddDate(0, 0, 2).Format(time.DateOnly)

	deliveryDate, _, _ := strings.Cut(o.DeliveryPlannedMoment, " ")
	if deliveryDate == dayAftertomorrow && o.AttributesMap["Регион доставки"] != "СПБ" {
		return false
	}

	return true
}

// MSCounterparty — контрагент МойСклад (entity/counterparty).
// Минимальный срез для справочника поставщиков: нужно только название.
type MSCounterparty struct {
	Name string `json:"name"`
}

// MSProduct — товар МойСклад (entity/product), срез для каталога:
// идентификация (id, code, name), единица измерения и кастомные атрибуты.
// Цены и НДС заполняются только у выборок синка прайса (FetchProductPrices*).
type MSProduct struct {
	ID   string `json:"id"`
	Code string `json:"code"`
	Name string `json:"name"`
	Uom  struct {
		Meta struct {
			Href string `json:"href"`
		} `json:"meta"`
	} `json:"uom"`
	Attributes []MSAttribute `json:"attributes"`

	// Цены и НДС. Все поля необязательные: у товара без цен в ответе их может
	// не быть. Поля НДС — УКАЗАТЕЛИ: при useParentVat=true МС НЕ отдаёт
	// vat/vatEnabled/effectiveVat/effectiveVatEnabled вовсе (НДС наследуется
	// от группы) — отсутствие ключа не должно ронять разбор.
	BuyPrice            *MSBuyPrice   `json:"buyPrice"`            // закупочная цена — ОДИН объект, не массив
	SalePrices          []MSSalePrice `json:"salePrices"`          // по одному элементу на тип цены
	EffectiveVat        *int          `json:"effectiveVat"`        // реальная ставка, %; (0,false) — «без НДС»
	EffectiveVatEnabled *bool         `json:"effectiveVatEnabled"` // nil — поля в ответе нет
	UseParentVat        bool          `json:"useParentVat"`        // true — НДС от группы, полей НДС нет
}

// MSAttribute — кастомный атрибут товара. Type — тип атрибута из метаданных
// МС (string, customentity, employee...); Value — сырое JSON-значение
// (строка, число, bool или объект {"name": ...} для справочников).
type MSAttribute struct {
	Type  string          `json:"type"`
	Name  string          `json:"name"`
	Value json.RawMessage `json:"value"`
}

// MSProductList — ответ /entity/product. Пагинация по offset/limit.
type MSProductList struct {
	Meta struct {
		Size   int `json:"size"`
		Limit  int `json:"limit"`
		Offset int `json:"offset"`
	} `json:"meta"`
	Rows []MSProduct `json:"rows"`
}

// MSBuyPrice — закупочная цена товара (buyPrice — ОДИН объект, НЕ массив
// buyPrices). Value — КОПЕЙКИ (JSON Float, но целое).
type MSBuyPrice struct {
	Value    float64    `json:"value"`
	Currency *MSMetaRef `json:"currency"`
}

// MSSalePrice — цена продажи из массива salePrices: по одному элементу на тип
// цены (у нас тип ровно один — «Цена продажи»). Value — КОПЕЙКИ.
type MSSalePrice struct {
	Value     float64     `json:"value"`
	Currency  *MSMetaRef  `json:"currency"`
	PriceType MSPriceType `json:"priceType"`
}

// MSPriceType — тип цены (priceType): id/name + meta-ссылка на справочник
// типов цен.
type MSPriceType struct {
	ID   string              `json:"id"`
	Name string              `json:"name"`
	Meta MSSalePriceTypeMeta `json:"meta"`
}

// MSSalePriceTypeMeta — meta типа цены (href/type/mediaType).
type MSSalePriceTypeMeta struct {
	Href      string `json:"href"`
	Type      string `json:"type"`
	MediaType string `json:"mediaType"`
}

// ProfitFilter — фильтры отчёта прибыльности (report/profit/byproduct).
// Фильтр принимает ПОЛНЫЕ href'ы, а не id (id → ошибка 1014, проверено);
// href'ы клиент собирает сам (refHref), юзкейс передаёт голые id:
// ProductIDs — пачка товаров (filter=product=<href1>;product=<href2>…);
// ProductFolderID — группа (filter=productFolder=<href>); задаётся один из них.
type ProfitFilter struct {
	ProductIDs      []string // id товаров
	ProductFolderID string   // id группы (альтернатива ProductIDs)
}

// ProfitReport — ответ отчёта прибыльности. Строки — по товарам с продажами
// за запрошенный период [momentFrom, momentTo]; период в строке отсутствует.
type ProfitReport struct {
	Meta struct {
		Size   int `json:"size"`
		Limit  int `json:"limit"`
		Offset int `json:"offset"`
	} `json:"meta"`
	Rows []ProfitRow `json:"rows"`
}

// ProfitRow — строка отчёта: товар и продажи за запрошенный период.
type ProfitRow struct {
	Assortment struct {
		Meta struct {
			Href string `json:"href"`
		} `json:"meta"`
		Name string `json:"name"`
		UOM  struct {
			Name string `json:"name"`
		} `json:"uom"`
	} `json:"assortment"`
	SellQuantity   float64 `json:"sellQuantity"`
	ReturnQuantity float64 `json:"returnQuantity"`
}

// MSUOM — единица измерения МойСклад (entity/uom): нужно только название.
type MSUOM struct {
	Name string `json:"name"`
}
