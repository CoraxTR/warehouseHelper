package app

import (
	"context"
	"net/http"
	"time"
	ausecase "warehouseHelper/internal/auditsearch/usecase"
	asucase "warehouseHelper/internal/averagesales/usecase"
	aucase "warehouseHelper/internal/avgweight/usecase"
	"warehouseHelper/internal/collab"
	ccase "warehouseHelper/internal/collab/usecase"
	cphotos "warehouseHelper/internal/complaints/photostore"
	cucase "warehouseHelper/internal/complaints/usecase"
	"warehouseHelper/internal/config"
	cz2usecase "warehouseHelper/internal/cz2/usecase"
	ducecase "warehouseHelper/internal/daystate/usecase"
	myhttp "warehouseHelper/internal/delivery/http"
	"warehouseHelper/internal/discounts"
	ducase "warehouseHelper/internal/discounts/usecase"
	gucase "warehouseHelper/internal/goods/usecase"
	iucase "warehouseHelper/internal/inventory/usecase"
	"warehouseHelper/internal/msclient/client"
	orderscache "warehouseHelper/internal/msclient/ordercache"
	"warehouseHelper/internal/msclient/pdfpreloader"
	msucase "warehouseHelper/internal/msclient/usecase"
	"warehouseHelper/internal/msclient/workerpool"
	mordersuc "warehouseHelper/internal/msorders/usecase"
	msu "warehouseHelper/internal/mssuppliers/usecase"
	nucase "warehouseHelper/internal/notifications/usecase"
	oucase "warehouseHelper/internal/ordercoeff/usecase"
	"warehouseHelper/internal/pdfexport"
	"warehouseHelper/internal/qrcodes/photostore"
	qucase "warehouseHelper/internal/qrcodes/usecase"
	"warehouseHelper/internal/receiving"
	rucase "warehouseHelper/internal/receiving/usecase"
	"warehouseHelper/internal/refgo/export/excel"
	"warehouseHelper/internal/refgo/registry"
	rgucase "warehouseHelper/internal/refgo/usecase"
	"warehouseHelper/internal/repository/postgres"
	rwucase "warehouseHelper/internal/reservewatch/usecase"
	retucase "warehouseHelper/internal/returns/usecase"
	scucase "warehouseHelper/internal/sitecheck/usecase"
	"warehouseHelper/internal/stock"
	sucase "warehouseHelper/internal/stock/usecase"
	stockws "warehouseHelper/internal/stock/ws"
	srucase "warehouseHelper/internal/stockreport/usecase"
	tusecase "warehouseHelper/internal/tasks/usecase"
	"warehouseHelper/internal/telegram"
	"warehouseHelper/internal/tempcleaner"
	"warehouseHelper/internal/tempdir"
	wucase "warehouseHelper/internal/wiki/usecase"
)

type DIContainer struct {
	// Инфраструктура
	config       *config.Config
	msrl         *workerpool.MSOutRateLimiter
	wp           *workerpool.MSWorkerPool
	msc          *client.MSAPIClient
	orepo        *postgres.PGClient
	msconv       *client.MSConverter
	xlxsexporter *excel.ExcelExporter
	pdfservice   *pdfexport.Service
	ordercache   *orderscache.OrderCache
	pdfpreloader *pdfpreloader.PDFPreloader
	tempcleaner  *tempcleaner.TempCleaner
	xlsximporter rgucase.RefGoXlsxParser
	tg           *telegram.Notifier
	stockStatus  *stockStatusNotifier
	complaintsUC *cucase.UseCase
	tasksUC      *tusecase.UseCase
	notifUC      *nucase.UseCase

	// Юзкейсы
	syncUC          *msucase.SyncUseCase
	ordersUC        *msucase.OrdersUseCase
	shipmentEnsurer *msucase.OrderShipmentEnsurer
	excelExportUC   *rgucase.ExportToExcelUseCase
	pdfExportUC     *rgucase.ExportOrderPDFUseCase
	barcodeExportUC *rgucase.ExportBarcodesToExcelUseCase
	refGoCheckUC    *rgucase.RefGoCheckAgainstUseCase
	wikiUC          *wucase.WikiUseCase
	goodsUC         *gucase.GoodsUseCase
	pricesPoller    *gucase.PricesPoller
	averageSalesUC  *asucase.UseCase
	orderCoeffUC    *oucase.UseCase
	dayStateUC      *ducecase.UseCase
	qrUC            *qucase.QRUseCase
	cz2UC           *cz2usecase.UseCase
	msUC            *msu.MSSuppliersUseCase
	msOrdersUC      *mordersuc.UseCase
	msFormsUC       *mordersuc.FormsUseCase
	returnsUC       *retucase.UseCase
	reserveWatchUC  *rwucase.UseCase
	siteCheckUC     *scucase.UseCase
	stockUC         *sucase.StockUseCase
	stockReportUC   *srucase.UseCase
	discountsUC     *ducase.UseCase
	auditSearchUC   *ausecase.UseCase
	stockHub        *stockws.Hub
	receiveBarcodes *rucase.BarcodeEditor
	receivingUC     *rucase.ReceivingUseCase
	avgWeightUC     *aucase.UseCase
	collabUC        *ccase.UseCase
	inventoryUC     *iucase.UseCase

	// Хэндлеры
	mux      *http.ServeMux
	handlers *myhttp.Handler
}

func NewDIContainer() *DIContainer {
	return &DIContainer{}
}

func (d *DIContainer) Config() *config.Config {
	if d.config == nil {
		d.config = config.NewConfig()
	}

	return d.config
}
func (d *DIContainer) MSRateLimiter() *workerpool.MSOutRateLimiter {
	if d.msrl == nil {
		d.msrl = workerpool.NewMSOutRateLimiter(d.Config().MSConfig)
	}

	return d.msrl
}

func (d *DIContainer) MSWorkerPool() *workerpool.MSWorkerPool {
	if d.wp == nil {
		d.wp = workerpool.NewMSWorkerPool(d.Config().MSConfig)
	}

	return d.wp
}

func (d *DIContainer) MSClient() *client.MSAPIClient {
	if d.msc == nil {
		d.msc = client.NewMSAPIClient(d.Config(), d.MSWorkerPool(), d.OrderCache())
	}

	return d.msc
}

func (d *DIContainer) OrdersRepository() *postgres.PGClient {
	if d.orepo == nil {
		d.orepo = postgres.NewPGClient(d.Config().PGConfig)
	}

	return d.orepo
}

func (d *DIContainer) MSConverter() *client.MSConverter {
	if d.msconv == nil {
		d.msconv = client.NewMSConverter()
	}

	return d.msconv
}

func (d *DIContainer) OrderCache() *orderscache.OrderCache {
	if d.ordercache == nil {
		d.ordercache = orderscache.NewOrderCache()
	}

	return d.ordercache
}

func (d *DIContainer) PdfPreloader() *pdfpreloader.PDFPreloader {
	if d.pdfpreloader == nil {
		d.pdfpreloader = pdfpreloader.NewPDFPreloader(d.MSClient())
	}

	return d.pdfpreloader
}

func (d *DIContainer) SyncUC() *msucase.SyncUseCase {
	if d.syncUC == nil {
		d.syncUC = msucase.NewSyncUsecase(d.MSClient(), d.OrdersRepository(), d.MSConverter(),
			d.Config().RefGoConfig, d.PdfPreloader())
	}

	return d.syncUC
}
func (d *DIContainer) OrdersUC() *msucase.OrdersUseCase {
	if d.ordersUC == nil {
		d.ordersUC = msucase.NewOrdersUseCase(d.OrdersRepository(), d.MSClient(), d.MSConverter(),
			d.PdfPreloader())
	}

	return d.ordersUC
}

func (d *DIContainer) ExcelExporter() rgucase.ExcelExporter {
	if d.xlxsexporter == nil {
		d.xlxsexporter = excel.NewExcelExporter()
	}

	return d.xlxsexporter
}

func (d *DIContainer) ExcelBarcodeExporter() rgucase.ExcelBarcodesExporter {
	if d.xlxsexporter == nil {
		d.xlxsexporter = excel.NewExcelExporter()
	}

	return d.xlxsexporter
}

func (d *DIContainer) TempCleaner() rgucase.TempCleaner {
	if d.tempcleaner == nil {
		d.tempcleaner = tempcleaner.NewTempCleaner(tempdir.Dir)
	}

	return d.tempcleaner
}

func (d *DIContainer) XlsxImporter() rgucase.RefGoXlsxParser {
	if d.xlsximporter == nil {
		d.xlsximporter = registry.NewxlsxImporter()
	}

	return d.xlsximporter
}

func (d *DIContainer) TelegramNotifier() *telegram.Notifier {
	if d.tg == nil {
		d.tg = telegram.NewNotifier(d.Config().TelegramConfig)
	}

	return d.tg
}

// StockStatusNotifier — уведомления о смене наличия в общий канал telegram
// (имя товара — из каталога, задача с кнопкой отметки — модуль «Внутренние
// задачи»; без TG_COMMON_CHAT_ID задачи не создаются).
func (d *DIContainer) StockStatusNotifier() *stockStatusNotifier {
	if d.stockStatus == nil {
		d.stockStatus = NewStockStatusNotifier(d.TasksUC(), d.GoodsUC())
	}

	return d.stockStatus
}

func (d *DIContainer) ShipmentEnsurer() *msucase.OrderShipmentEnsurer {
	if d.shipmentEnsurer == nil {
		d.shipmentEnsurer = msucase.NewOrderShipmentEnsurer(d.MSClient(), d.TelegramNotifier(), d.CZ2UC(), d.OrdersRepository())
	}

	return d.shipmentEnsurer
}

func (d *DIContainer) ExcelExportUC() *rgucase.ExportToExcelUseCase {
	if d.excelExportUC == nil {
		d.excelExportUC = rgucase.NewExportToExcelUseCase(d.ExcelExporter(), d.OrdersUC(), d.MSClient(),
			d.ShipmentEnsurer(), d.TempCleaner(), d.Config().TempCleanupMaxAge)
	}

	return d.excelExportUC
}

// PDFService — печать бланков заказов (нижний слой pdfexport): бланки качает
// MSClient (печатный шаблон МС), слияние пачки — экспортёр pdfcpu. Пакет общий
// для модулей refgo и msorders, поэтому связка живёт здесь.
func (d *DIContainer) PDFService() *pdfexport.Service {
	if d.pdfservice == nil {
		d.pdfservice = pdfexport.NewService(d.MSClient(), pdfexport.NewExporter())
	}

	return d.pdfservice
}

func (d *DIContainer) PdfExportUC() *rgucase.ExportOrderPDFUseCase {
	if d.pdfExportUC == nil {
		d.pdfExportUC = rgucase.NewExportOrderPDFUseCase(d.PDFService(), d.PdfPreloader())
	}

	return d.pdfExportUC
}

func (d *DIContainer) BarcodeExportUC() *rgucase.ExportBarcodesToExcelUseCase {
	if d.barcodeExportUC == nil {
		d.barcodeExportUC = rgucase.NewExportBarcodesToExcelUseCase(d.ExcelBarcodeExporter(), d.OrdersRepository())
	}

	return d.barcodeExportUC
}

func (d *DIContainer) RefGoCheckAgainstUC() *rgucase.RefGoCheckAgainstUseCase {
	if d.refGoCheckUC == nil {
		d.refGoCheckUC = rgucase.NewRefGoCheckAgainstUseCase(d.OrdersRepository(), d.XlsxImporter(), d.Config().RefGoConfig)
	}

	return d.refGoCheckUC
}

// WikiUC — сценарий работы с вики-страницами; PGClient реализует WikiRepository.
func (d *DIContainer) WikiUC() *wucase.WikiUseCase {
	if d.wikiUC == nil {
		d.wikiUC = wucase.NewWikiUseCase(d.OrdersRepository())
	}

	return d.wikiUC
}

// GoodsUC — сценарии «Продукция»: дерево папок/товаров из МС и выгрузка
// каталога; MSClient реализует gucase.ProductFolderClient и gucase.ProductClient,
// PGClient — gucase.ProductsRepository и gucase.OrderSchedulesRepository,
// SuppliersUC — gucase.SupplierDirectory (справочник поставщиков для формы
// «Варианты заказа»; чужие таблицы каталог читает методом модуля-владельца).
func (d *DIContainer) GoodsUC() *gucase.GoodsUseCase {
	if d.goodsUC == nil {
		d.goodsUC = gucase.NewGoodsUseCase(d.MSClient(), d.MSClient(), d.OrdersRepository(), d.WikiUC())
		d.goodsUC.SetOrderScheduleStore(d.OrdersRepository(), d.SuppliersUC(), d.ReceiveBarcodes())
		// Календарь продаж: обороты (средние) и коэффициенты периодов — чужие модули.
		d.goodsUC.SetCalendarStore(d.AverageSalesUC(), d.OrderCoeffUC())
		if d.dayStateUC != nil {
			d.goodsUC.SetCalendarAvailability(d.dayStateUC)
		}
	}

	return d.goodsUC
}

// PricesPoller — фоновый обновитель цен каталога: полный проход по всем товарам
// (первый запуск и раз в календарный день, МСК) плюс инкремент правок по updated.
// MSClient реализует gucase.ProductPriceClient, PGClient — gucase.PricesRepository.
func (d *DIContainer) PricesPoller() *gucase.PricesPoller {
	if d.pricesPoller == nil {
		d.pricesPoller = gucase.NewPricesPoller(
			gucase.PricesConfig{PollInterval: d.Config().PricesConfig.PollInterval},
			d.OrdersRepository(),
			d.MSClient(),
		)
	}

	return d.pricesPoller
}

// AverageSalesUC — сценарии «Средние продажи»: обороты из отчёта прибыльности МС
// и средние продажи по окну. PGClient реализует aucase.Repository, MSClient —
// aucase.SalesClient, GoodsUC — aucase.ProductReader. GoodsUC получает обратную
// ссылку для фонового бэкфилла (интерфейс в goods, цикла пакетов нет).
func (d *DIContainer) AverageSalesUC() *asucase.UseCase {
	if d.averageSalesUC == nil {
		d.averageSalesUC = asucase.NewUseCase(d.OrdersRepository(), d.MSClient(), d.GoodsUC())
		d.GoodsUC().SetTurnoverBackfiller(d.averageSalesUC)
	}

	return d.averageSalesUC
}

// OrderCoeffUC — сценарии «Коэффициент изменения заказа»: приём событий
// от модулей-владельцев фактов и чтение коэффициентов по интервалам.
// PGClient реализует oucase.Repository, GoodsUC — oucase.ProductReader.
func (d *DIContainer) OrderCoeffUC() *oucase.UseCase {
	if d.orderCoeffUC == nil {
		d.orderCoeffUC = oucase.NewUseCase(d.OrdersRepository(), d.GoodsUC())
	}

	return d.orderCoeffUC
}

// DayStateUC — сценарии состояния товара по дням: утренний снапшот из
// product_stock, пересчёт строки по событиям стока (шов StockUC), доступность
// из календаря «Доступность товаров», эмитенты фактов в ordercoeff.
// PGClient реализует ducecase.Repository; GoodsUC — ducecase.CatalogProvider
// (каталог для страниц); OrderCoeffUC — SoldOutNotifier / UnavailableNotifier /
// SoldOutRollbackNotifier / SoldOutAdjuster (методы SoldOut, Unavailable,
// RollbackSoldOut, CancelSoldOut, RestoreSoldOut — каскадная коррекция
// «закончился» при бэктречной смене доступности).
func (d *DIContainer) DayStateUC() *ducecase.UseCase {
	if d.dayStateUC == nil {
		d.dayStateUC = ducecase.NewUseCase(d.OrdersRepository(), d.GoodsUC(), d.OrderCoeffUC(), d.OrderCoeffUC(), d.OrderCoeffUC(), d.OrderCoeffUC(), d.StockStatusNotifier())
	}

	// Календарь продаж читает доступность через шов каталога: 0 вместо
	// прочерка и окно среднего по активным ячейкам.
	d.GoodsUC().SetCalendarAvailability(d.dayStateUC)

	return d.dayStateUC
}

// CZ2UC — сценарии модуля «Честный знак 2.0»: заказ из МС по ссылке,
// маркированные товары, коды маркировки; PGClient реализует Repository.
func (d *DIContainer) CZ2UC() *cz2usecase.UseCase {
	if d.cz2UC == nil {
		d.cz2UC = cz2usecase.NewUseCase(d.MSClient(), d.OrdersRepository())
	}

	return d.cz2UC
}

// QRUC — сценарии модуля «Честный знак»; PGClient реализует qucase.QRRepository.
func (d *DIContainer) QRUC() *qucase.QRUseCase {
	if d.qrUC == nil {
		qrConfig := d.Config().QRConfig
		d.qrUC = qucase.NewQRUseCase(d.OrdersRepository(), photostore.NewStore(qrConfig.PhotosDir), qrConfig.PhotosDir, qrConfig.PhotosMaxAge)
	}

	return d.qrUC
}

// SuppliersUC — сценарии справочника поставщиков «МойСклад»; PGClient реализует
// msu.MSSuppliersRepository, MSClient — msu.CounterpartyClient, WikiUseCase —
// msu.WikiSupplierSynchronizer (страница вики поставщика создаётся/обновляется синком).
func (d *DIContainer) SuppliersUC() *msu.MSSuppliersUseCase {
	if d.msUC == nil {
		d.msUC = msu.NewMSSuppliersUseCase(d.OrdersRepository(), d.MSClient(), d.WikiUC(), d.ReceiveBarcodes())
		// Каталог нужен ценам товаров (название товара в списке цен). Обратная
		// зависимость каталога от поставщиков (справочник для вариантов заказа)
		// тоже ставится сеттером, поэтому порядок создания здесь не важен.
		d.msUC.SetCatalog(d.GoodsUC())
	}

	return d.msUC
}

// ReceiveBarcodes — сценарии ввода внешних кодов поставщика (приёмка);
// PGClient реализует rucase.BarcodeRepository / SupplierReader / CatalogReader,
// WikiUC — rucase.WikiBarcodeRef.
func (d *DIContainer) ReceiveBarcodes() *rucase.BarcodeEditor {
	if d.receiveBarcodes == nil {
		d.receiveBarcodes = rucase.NewBarcodeEditor(d.OrdersRepository(), d.OrdersRepository(), d.OrdersRepository(), d.WikiUC())
	}

	return d.receiveBarcodes
}

// AvgWeightUC — сценарии модуля «Средний вес»: приёмка передаёт единичные
// веса (RecordWeights), модуль пишет их, обрезает историю до лимита и через
// каталог (GoodsUC) и вики (WikiUC) обновляет средний вес. PGClient — aucase.Repository,
// GoodsUC — aucase.ProductWeightUpdater, WikiUC — aucase.WikiWeightUpdater.
func (d *DIContainer) AvgWeightUC() *aucase.UseCase {
	if d.avgWeightUC == nil {
		d.avgWeightUC = aucase.NewUseCase(d.OrdersRepository(), d.GoodsUC(), d.WikiUC(), d.Config().WeightsHistoryLimit)
	}

	return d.avgWeightUC
}

// ReceivingUC — сценарии приёмки (кеш поставщика, резолв сканов, сохранение);
// PGClient реализует rucase.ReceiveRepository, StockUC — rucase.StockAccepter,
// AvgWeightUC — rucase.WeightRecorder.
func (d *DIContainer) ReceivingUC() *rucase.ReceivingUseCase {
	if d.receivingUC == nil {
		d.receivingUC = rucase.NewReceivingUseCase(d.OrdersRepository(), d.StockUC(), d.AvgWeightUC())
	}

	return d.receivingUC
}

// CollabUC — сценарии совместного сканирования: комнаты, в которых одну приёмку
// собирают с нескольких машин (хост + гости). Хранилище — в памяти процесса:
// перезапуск приложения = гости подключаются заново (решение владельца
// 01.10.2026, таблиц и миграций нет). Пустой TTL — дефолт модуля (6 часов).
func (d *DIContainer) CollabUC() *ccase.UseCase {
	if d.collabUC == nil {
		d.collabUC = ccase.NewUseCase(collab.NewStore(time.Now), 0)
	}

	return d.collabUC
}

// StockHub — вебсокет-хаб модуля «Сроки» (клиенты обеих страниц).
func (d *DIContainer) StockHub() *stockws.Hub {
	if d.stockHub == nil {
		d.stockHub = stockws.NewHub()
	}

	return d.stockHub
}

// StockUC — сценарии модуля «Сроки»: кэш остатков и ручные скидки.
// PGClient реализует sucase.Repository, StockHub — sucase.Publisher,
// DayStateUC — sucase.DayStateRecorder (шов состояния по дням).
// Кэш прогревается при старте (app.initStockCache); шов «каталог изменился»:
// goods после выгрузки/правки товаров перечитывает кэш через ReloadCatalog
// (новые позиции видны на страницах без рестарта).
func (d *DIContainer) StockUC() *sucase.StockUseCase {
	if d.stockUC == nil {
		d.stockUC = sucase.NewStockUseCase(d.OrdersRepository(), d.StockHub(), d.DayStateUC(), d.TelegramNotifier())
		// GoodsUC() создаётся здесь же (DayStateUC → GoodsUC), рекурсии нет:
		// goods не тянет StockUC. Вызов до первого запроса — слушатель на месте.
		d.GoodsUC().SetCatalogChangeListener(d.stockUC)
	}

	return d.stockUC
}

// StockReportUC — ежедневный отчёт «остатки против средних продаж» в чат
// управления складом: StockUC — StockReader (кэш остатков), AverageSalesUC —
// SalesReader (средние за неделю), OrderCoeffUC — CoeffReader (коэффициент
// текущего периода: блок «избыток» отбирается по нему), TelegramNotifier —
// Notifier (отдельный чат управления, TG_WAREHOUSE_MANAGEMENT_CHAT_ID).
// Своего хранилища у модуля нет.
func (d *DIContainer) StockReportUC() *srucase.UseCase {
	if d.stockReportUC == nil {
		d.stockReportUC = srucase.New(d.StockUC(), d.AverageSalesUC(), d.DiscountsUC(), d.TelegramNotifier())
	}

	return d.stockReportUC
}

// DiscountsUC — сценарии модуля «Скидки»: расчёт по сроку и избытку, реестр
// пар, ТГ-слот и дайджест. Швы: PGClient — Repository (вход расчёта, история
// слотов, маркеры дня), AverageSalesUC — Turnover (пакетные обороты),
// TelegramNotifier — каналы склада и общего чата, discountsWriter — запись
// скидок через модуль «Сроки».
//
// Здесь же замыкается событие стока: лот изменился (приёмка, подбор, ручная
// скидка) → товар отмечен для свежего оборота в ближайшем тике избытка.
func (d *DIContainer) DiscountsUC() *ducase.UseCase {
	if d.discountsUC == nil {
		d.discountsUC = ducase.NewUseCase(
			d.OrdersRepository(),
			d.AverageSalesUC(),
			discountsWriter{stock: d.StockUC()},
			d.TelegramNotifier(),
			d.TasksUC(),
			d.TelegramNotifier(),
			time.Now,
		)
		// Ёмкость активных скидок (окно сайта) — из настроек: по ней дайджест
		// делит позиции на активные и «доступно для допродажи».
		d.discountsUC.SetWindowCap(d.Config().DiscountWindowCap)
		// StockUC() создан выше (скидки пишутся через него), рекурсии нет:
		// stock не тянет DiscountsUC. Вызов до первого запроса — слушатель стоит.
		d.StockUC().SetLotChangeListener(d.discountsUC)
		// Приёмка спрашивает у скидок «будет ли избыток, если принять»: формула
		// остаётся здесь, приёмка получает готовые числа (адаптер ниже).
		d.ReceivingUC().SetSurplusForecaster(receivingSurplus{uc: d.discountsUC})
	}

	return d.discountsUC
}

// AuditSearchUC — модуль «Поиск удалений»: скан аудита МойСклада по ручным
// удалениям позиции из заказа. Задачи и прогресс живут в памяти процесса,
// рестарт их обнуляет.
func (d *DIContainer) AuditSearchUC() *ausecase.UseCase {
	if d.auditSearchUC == nil {
		d.auditSearchUC = ausecase.New(d.MSClient())
	}

	return d.auditSearchUC
}

// DiscountSchedule — расписание фоновых шагов модуля скидок из env-настроек
// (утро — как у снапшота состояний, ТГ-слот и подъём — свои времена).
func (d *DIContainer) DiscountSchedule() ducase.Schedule {
	cfg := d.Config()

	return ducase.Schedule{
		Morning:     cfg.DayStateSnapshotTime,
		Plan:        cfg.DiscountTGPlanTime,
		Raise:       cfg.DiscountTGRaiseTime,
		TelegramCap: cfg.DiscountTelegramCap,
	}
}

// discountsWriter — адаптер шва записи: правки модуля скидок (discounts.DiscountWrite)
// в шов модуля «Сроки» (stock.DiscountWrite). Скидками лота владеет stock
// (БД → кэш → событие), поэтому пишем его сценарием, а не своей таблицей.
type discountsWriter struct {
	stock *sucase.StockUseCase
}

func (w discountsWriter) SetDiscounts(ctx context.Context, writes []discounts.DiscountWrite) error {
	if len(writes) == 0 {
		return nil
	}
	out := make([]stock.DiscountWrite, 0, len(writes))
	for _, wr := range writes {
		out = append(out, stock.DiscountWrite{
			ProductID:     wr.ProductID,
			BestBefore:    wr.BestBefore,
			General:       wr.General,
			Telegram:      wr.Telegram,
			Source:        wr.Source,
			GeneralOwner:  wr.GeneralOwner,
			TelegramOwner: wr.TelegramOwner,
		})
	}

	return w.stock.SetDiscounts(ctx, out)
}

// ComplaintsUC — сценарии модуля «Жалобы»: обращения клиентов с фото
// (zip-архивы), статусы, уведомления в common_chat. PGClient реализует
// ComplaintRepository и CatalogReader (GetProductsByIDs), photostore.Store —
// PhotoStore, telegram.Notifier — ComplaintNotifier.
func (d *DIContainer) ComplaintsUC() *cucase.UseCase {
	if d.complaintsUC == nil {
		cc := d.Config().ComplaintsConfig
		d.complaintsUC = cucase.NewUseCase(
			d.OrdersRepository(),
			d.OrdersRepository(),
			cphotos.NewStore(cc.PhotosDir),
			d.TelegramNotifier(),
			cc.PublicURL,
		)
	}

	return d.complaintsUC
}

// TasksUC — сценарии модуля «Внутренние задачи»: уведомления общего канала
// (наличие и изменения скидок) открываются задачами с одноразовой кнопкой
// отметки, лента задач и база сотрудников — для страницы модуля. Швы:
// PGClient — Repository (задачи и сотрудники), TelegramNotifier — Notifier
// (сообщение-задача в общем канале, правка кнопок и текста, ответ на нажатие).
func (d *DIContainer) TasksUC() *tusecase.UseCase {
	if d.tasksUC == nil {
		d.tasksUC = tusecase.NewUseCase(d.OrdersRepository(), d.TelegramNotifier())
	}

	return d.tasksUC
}

// NotificationsUC — сценарии модуля «Уведомления»: страница раздела
// «Внутренние задачи», бот-диалог личных уведомлений и минутный проход
// рассылки. Данные — PGClient, отправка — TelegramNotifier.
func (d *DIContainer) NotificationsUC() *nucase.UseCase {
	if d.notifUC == nil {
		d.notifUC = nucase.New(d.OrdersRepository(), d.TelegramNotifier())
		d.notifUC.SetBot(d.TelegramNotifier())
	}

	return d.notifUC
}

// MSOrdersUC — сценарии раздела «Заказы» МойСклада
// детальная страница заказа (подбор) и возврат в сроки при переподборе.
// Схемы БД у модуля нет — MSClient реализует mordersuc.OrderClient, каталог
// склада подключается адаптером (PGClient отдаёт товары типом
// receiving.ProductRef, модулю нужен свой). Швы склада — StockUC: списание
// сроков подбора (PickStock) и приём вернувшихся в сроки единиц (AcceptStock),
// интерфейсы совпадают дословно; уведомления складу — TelegramNotifier.
func (d *DIContainer) MSOrdersUC() *mordersuc.UseCase {
	if d.msOrdersUC == nil {
		d.msOrdersUC = mordersuc.NewUseCase(
			d.MSClient(),
			orderCatalogAdapter{pg: d.OrdersRepository()},
			d.StockUC(),
			d.StockUC(),
			d.TelegramNotifier(),
		)
		// Статус «Вес подобран» (env): пусто — подбор статус не меняет.
		d.msOrdersUC.SetWeightPickedState(d.Config().Refs.WeightPickedStateID)
		// Журнал подбора (таблица order_picking) — PGClient напрямую: сигнатуры
		// шва совпадают дословно. Ответ на /sroki уходит в чат отправителя
		// (TelegramNotifier.SendDetails), ретеншен журнала — из конфига.
		d.msOrdersUC.SetPickingJournal(d.OrdersRepository())
		d.msOrdersUC.SetChatSender(d.TelegramNotifier())
		// Отметка «{номер заказа} +» в общий чат после успешного подбора.
		d.msOrdersUC.SetCommonNotifier(d.TelegramNotifier())
		d.msOrdersUC.SetShelfLifeRetention(d.Config().PickingRetention)
	}

	return d.msOrdersUC
}

// MSFormsUC — сценарии печати бланков заказов (страница «Печать бланков»):
// список заказов МС за день + слитый PDF по выделенным. Печать — нижний слой
// pdfexport (PDFService), поэтому шов печати отдельный от подбора.
func (d *DIContainer) MSFormsUC() *mordersuc.FormsUseCase {
	if d.msFormsUC == nil {
		d.msFormsUC = mordersuc.NewFormsUseCase(d.MSClient(), d.PDFService())
	}

	return d.msFormsUC
}

// orderCatalogAdapter — конвертация каталога на границе DI: PGClient
// реализует чужой контракт (receiving), msorders объявляет свой.
type orderCatalogAdapter struct {
	pg *postgres.PGClient
}

func (a orderCatalogAdapter) LoadCatalogProductsByCodes(ctx context.Context, codes []string) (map[string]mordersuc.CatalogProduct, error) {
	found, err := a.pg.LoadCatalogProductsByCodes(ctx, codes)
	if err != nil {
		return nil, err
	}

	out := make(map[string]mordersuc.CatalogProduct, len(found))
	for code, p := range found {
		out[code] = mordersuc.CatalogProduct{
			ProductID:    p.ProductID,
			InternalCode: p.InternalCode,
			Weighted:     p.Weighted,
		}
	}

	return out, nil
}

// LoadProductAverageWeights — средние веса штучных товаров (кг) по products.id;
// PGClient отдаёт примитивы, msorders использует их как есть.
func (a orderCatalogAdapter) LoadProductAverageWeights(ctx context.Context, productIDs []string) (map[string]float64, error) {
	return a.pg.LoadProductAverageWeights(ctx, productIDs)
}

// ReturnsUC — «Возврат в продажу»: наблюдатель журнала действий МС (audit)
// и страница расформирования отменённых/урезанных заказов. PGClient
// реализует Repo (return_events/return_cursor) и Catalog (чтение products),
// MSClient — AuditAPI (audit/positions), StockUC принимает остатки,
// TelegramNotifier шлёт сообщения складу и удаляет их после обработки.
func (d *DIContainer) ReturnsUC() *retucase.UseCase {
	if d.returnsUC == nil {
		msc := d.Config().MSConfig
		d.returnsUC = retucase.NewUseCase(
			retucase.Config{
				CancelledStateID: msc.CancelledStateID,
				SkipSources:      msc.SkipAuditSources,
				PublicURL:        d.Config().PublicURL,
			},
			d.MSClient(),
			d.OrdersRepository(),
			d.OrdersRepository(),
			d.StockUC(),
			d.TelegramNotifier(),
			d.MSClient(),
		)
		// Расформирование снимает даты подобранных единиц из журнала подбора
		// (модуль msorders): отмена — весь заказ, удаление позиций — по товарам.
		d.returnsUC.SetShelfLife(d.MSOrdersUC())
	}

	return d.returnsUC
}

// InventoryUC — сценарий инвентаризации: виды инвентаризации каталога,
// создание документа в МС и замена остатков «Сроков» по сканам. GoodsUC
// реализует iucase.Catalog (методы модуля «Продукция»), MSClient —
// iucase.MSClient (создание документа и признак настроенного склада), StockUC —
// iucase.Sroki (ReplaceInventoryLots модуля «Сроки»).
func (d *DIContainer) InventoryUC() *iucase.UseCase {
	if d.inventoryUC == nil {
		d.inventoryUC = iucase.New(d.GoodsUC(), d.MSClient(), d.StockUC())
	}

	return d.inventoryUC
}

// ReserveWatchUC — «Контроль резервов заказов»: раз в минуту лист заказов
// в рабочих статусах с плановой отгрузкой в окне, сверка резерва позиций
// с quantity, уведомления в чат склада с кнопкой «Подобрать». PGClient
// реализует Repo (reserve_notices) и Catalog (чтение products), MSClient —
// Orders (лист окна + позиции), TelegramNotifier шлёт/удаляет сообщения.
func (d *DIContainer) ReserveWatchUC() *rwucase.UseCase {
	if d.reserveWatchUC == nil {
		msc := d.Config().MSConfig
		d.reserveWatchUC = rwucase.NewUseCase(
			rwucase.Config{
				StateIDs:  msc.ReserveWatchStates,
				PublicURL: d.Config().PublicURL,
			},
			d.MSClient(),
			d.OrdersRepository(),
			d.OrdersRepository(),
			d.TelegramNotifier(),
		)
	}

	return d.reserveWatchUC
}

// SiteCheckUC — модуль «Проверка сайта»: в 0 минут каждого часа раз в 30 секунд
// тянет фид сайта, обрабатывает первый фид текущего часа и сверяет позиции
// каталога с url на сайте; расхождения уходят задачами в общий канал, сбой самой
// проверки (фид не обновился) — сообщением в чат склада. HTTP-адаптер —
// siteCheckFeed (app), каталог — goods (SiteCheckTargets), остатки и скидка
// позиции — stock (SiteCheckPositions), задачи — tasks, чат склада — telegram.
func (d *DIContainer) SiteCheckUC() *scucase.UseCase {
	if d.siteCheckUC == nil {
		cfg := d.Config().SiteCheckConfig
		d.siteCheckUC = scucase.NewUseCase(
			scucase.Config{PollInterval: cfg.PollInterval, MaxAttempts: cfg.MaxAttempts},
			NewSiteCheckFeed(cfg.FeedURL),
			d.GoodsUC(),
			d.StockUC(),
			d.TasksUC(),
			d.TelegramNotifier(),
		)
	}

	return d.siteCheckUC
}

func (d *DIContainer) Handler() *myhttp.Handler {
	if d.handlers == nil {
		d.handlers = myhttp.NewHandler(d.SyncUC(), d.OrdersUC(), d.ExcelExportUC(), d.PdfExportUC(), d.BarcodeExportUC(), d.RefGoCheckAgainstUC(), d.WikiUC(), d.GoodsUC(), d.DayStateUC(), d.QRUC(), d.SuppliersUC(), d.StockUC(), d.StockHub(), d.ReceiveBarcodes(), d.ReceivingUC(), d.ComplaintsUC(), d.TasksUC(), d.MSOrdersUC(), d.MSFormsUC(), d.ReturnsUC(), d.CollabUC(), d.InventoryUC(), d.DiscountsUC(), d.CZ2UC(), d.AuditSearchUC(), d.NotificationsUC(), d.Config().DiscountWindowCap, d.Config().DiscountTelegramCap)
	}

	return d.handlers
}

func (d *DIContainer) MUX() *http.ServeMux {
	if d.mux == nil {
		d.mux = myhttp.NewRouter(d.Handler())
	}

	return d.mux
}

// Close останавливает и закрывает созданные зависимости в порядке «от
// внешнего к внутреннему»: сначала те, кто сам что-то качает/пишет (и ждёт
// свои горутины), затем фоновые задачи модулей, пул БД — последним (им
// пользуются все). Порядок = корректность: каждый шаг останавливает того, кто
// может дёрнуть закрываемое ниже.
//
// Проверки на nil обязательны: геттеры ленивые и создают объект при вызове,
// поэтому звать их на остановке нельзя — это построило бы зависимости
// (и сходило в МС/БД) прямо в момент закрытия. Нет поля — значит, объект не
// создавался и закрывать нечего.
//
// Возвращает error для единого контракта с App.Shutdown (остановки сейчас
// ошибок не возвращают); если появятся шаги, которые могут упасть, —
// собирать их здесь через errors.Join.
func (d *DIContainer) Close() error {
	// 1. Предзагрузка PDF — первой и с ожиданием: StopPreloading ждёт воркеров,
	// а они качают бланки через воркерпул МС. Закрой пул раньше — докачка упадёт
	// с «клиент остановлен» (и оставит битые файлы в temp).
	if d.pdfpreloader != nil {
		d.pdfpreloader.StopPreloading()
	}

	// 2. Бэкфилл средних продаж: свой ctx от context.Background(), поэтому
	// отмена корневого ctx приложения (Shutdown) его НЕ гасит — останавливать
	// явно и раньше воркерпула МС: Stop отменяет задачи и ждёт горутины, а они
	// ходят в МС и пишут в БД. Иначе выживший бэкфилл упёрся бы в закрытый
	// воркерпул и закрытый пул БД.
	if d.averageSalesUC != nil {
		d.averageSalesUC.Stop()
	}

	// 3. Фоновая пометка отгрузок РефГо (ExportOrders → processOrdersShipments):
	// свой ctx от context.Background() и походы в МС через воркерпул. Поэтому
	// остановка до пула: иначе пометки получат ErrPoolStopped, и часть
	// заказов останется помеченной в базе, но не в МС.
	if d.excelExportUC != nil {
		d.excelExportUC.Stop()
	}

	// 4. Воркерпул МС — после всех, кто в него ходит: Submit отдаёт
	// ErrPoolStopped, воркеры дожидаются.
	if d.wp != nil {
		d.wp.Stop()
	}

	// 5. Пул БД — последним: им пользуются все остальные.
	if d.orepo != nil {
		d.orepo.Close()
	}

	return nil
}

// receivingSurplus — адаптер приёмки к расчёту избытка модуля скидок: формула
// (Q > v × D) живёт в скидках, приёмка получает числа в своих типах и о
// внутренностях расчёта не знает. Ставится в сборке ниже (DiscountsUC).
type receivingSurplus struct {
	uc *ducase.UseCase
}

// SurplusAfter — избыток после приёмки: приход уходит в расчёт как партии
// (единица приёмки = штука), текущий остаток расчёт берёт своим снапшотом стока.
func (a receivingSurplus) SurplusAfter(ctx context.Context, now time.Time, incoming []receiving.IncomingLot) ([]receiving.ExcessLot, error) {
	lots := make([]discounts.IncomingLot, 0, len(incoming))
	for _, lot := range incoming {
		lots = append(lots, discounts.IncomingLot{
			ProductID:   lot.ProductID,
			Name:        lot.Name,
			BestBefore:  lot.BestBefore,
			Qty:         lot.Qty,
			ShelfLife:   lot.ShelfLife,
			TrackWeekly: lot.TrackWeekly,
		})
	}

	forecast, err := a.uc.SurplusAfter(ctx, now, lots)
	if err != nil {
		return nil, err
	}

	out := make([]receiving.ExcessLot, 0, len(forecast))
	for _, lot := range forecast {
		out = append(out, receiving.ExcessLot{
			ProductID:  lot.ProductID,
			BestBefore: lot.BestBefore,
			CumQty:     lot.CumQty,
			PlannedQty: lot.PlannedQty,
			Excess:     lot.Excess,
		})
	}

	return out, nil
}
