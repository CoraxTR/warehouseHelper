package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	cucase "warehouseHelper/internal/complaints/usecase"
	"warehouseHelper/internal/config"
	ducase "warehouseHelper/internal/discounts/usecase"
	"warehouseHelper/internal/metrics"
	msucase "warehouseHelper/internal/msclient/usecase"
	nucase "warehouseHelper/internal/notifications/usecase"
	tusecase "warehouseHelper/internal/tasks/usecase"
	"warehouseHelper/internal/telegram"
)

type App struct {
	di         *DIContainer
	httpServer *http.Server

	// ctx — корневой контекст приложения: живёт дольше initDeps, отменяется
	// только в Shutdown, чтобы фон (тикеры, поллеры, наблюдатели) завершился
	// одним сигналом, а не каждый по своему.
	//nolint:containedctx // корень жизненного цикла: прокидывать ctx через все инициализаторы смысла нет, его отменяет именно Shutdown
	ctx    context.Context
	cancel context.CancelFunc

	// wg считает фоновые горутины приложения: Shutdown ждёт их завершения,
	// иначе процесс выйдет посреди записи в БД.
	wg sync.WaitGroup

	// RefGoCheckAgainstModule включает модуль сверки с перевозчиком.
	// Выставляется в false, если в .env не заданы параметры модуля.
	RefGoCheckAgainstModule bool
}

func New() *App {
	ctx, cancel := context.WithCancel(context.Background())

	a := &App{
		di:     NewDIContainer(),
		ctx:    ctx,
		cancel: cancel,
	}

	a.initDeps()

	a.RefGoCheckAgainstModule = a.di.Config().CheckAgainstModule

	return a
}

// Run поднимает http-сервер и ждёт либо сигнала остановки (Ctrl+C/SIGTERM),
// либо падения сервера. Любой из исходов завершается Shutdown: закрыть
// ресурсы нужно и при ошибке запуска (например, занятый порт).
func (a *App) Run() error {
	errCh := make(chan error, 1)

	go func() {
		if err := a.httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	select {
	case err := <-errCh:
		// Сервер упал сам — всё равно гасим ресурсы: разделять «упал» и
		// «остановили» незачем, набор действий один.
		// stop() до Shutdown — симметрично signal-ветке: возвращаем обработку
		// сигналов по умолчанию, чтобы второй Ctrl+C убил процесс сразу, а не
		// ждал таймаутов остановки (порт занят — ждать особенно незачем).
		stop()

		shutdownErr := a.Shutdown()

		return errors.Join(err, shutdownErr)

	case <-ctx.Done():
		// Вернуть обработку сигналов по умолчанию: второй Ctrl+C убьёт
		// процесс сразу, не дожидаясь таймаутов остановки.
		stop()
	}

	slog.Info("получен сигнал остановки: новые запросы не принимаем, ждём активные и фоновые задачи")

	return a.Shutdown()
}

// Shutdown останавливает приложение снаружи внутрь: сначала сервер (новые
// запросы не принимаются, активные дорабатывают), затем живые ws-соединения,
// затем фон, и только потом ресурсы БД. Порядок важен: закрой пул раньше —
// активные запросы упадут с ошибкой БД вместо того, чтобы доработать.
func (a *App) Shutdown() error {
	var errs []error

	// 1. HTTP: перестаём принимать новое. Долгие запросы (выгрузка, печать
	// бланков пачкой, экспорт Excel) успевают доработать и отдать файл.
	if err := shutdownHTTPServer(a.httpServer, httpShutdownTimeout); err != nil {
		errs = append(errs, err)
	}

	// 2. Веб-сокеты «Сроков» hijack'нуты: http.Server их не закрывает и не
	// ждёт, поэтому закрываем хаб сами. Только если он создан: ленивый геттер
	// построил бы хаб (и полстраницы роутера) прямо на остановке.
	if a.di.stockHub != nil {
		a.di.stockHub.Close()
	} else {
		slog.Debug("ws: хаб не создавался — закрывать нечего")
	}

	// 3. Фон: отменяем корневой ctx (один сигнал всем тикерам и поллерам) и
	// ждём их. Не дождались — не блокируем процесс, но помечаем остановку как
	// неполную: main по этой ошибке отличит «штатно» от «бросили работу».
	a.cancel()
	if !waitBackground(&a.wg, backgroundShutdownTimeout) {
		errs = append(errs, ErrStopIncomplete)
	}

	// 4. Ресурсы модулей (предзагрузка PDF, воркерпул МС, бэкфилл, пул БД) —
	// после того, как все, кто ими пользовался, остановлены.
	if err := a.di.Close(); err != nil {
		errs = append(errs, err)
	}

	slog.Info("приложение остановлено")

	return errors.Join(errs...)
}

// background запускает фоновую задачу от корневого контекста приложения и
// учитывает её в wg — Shutdown дождётся всех. name нужен только для debug-лога:
// при отмене ctx задачи выходят штатно, имя помогает понять, кто это был.
func (a *App) background(name string, fn func()) {
	a.wg.Go(func() {
		fn()

		slog.Debug("фон: задача завершилась", "задача", name)
	})
}

func (a *App) initDeps() {
	inits := []func(){
		a.initHTTPServer,
		a.initStockCache,
		a.initStockFreeze,
		a.initStockReport,
		a.initDayState,
		a.initAverageSales,
		a.initDiscounts,
		a.initTableSizes,
		a.initComplaints,
		a.initBotPoller,
		a.initReturns,
		a.initReserveWatch,
		a.initSiteCheck,
		a.initPrices,
		a.initMSOrders,
		a.initNotifications,
	}

	for _, init := range inits {
		init()
	}
}

// initDiscounts запускает расписание модуля скидок: утренний шаг (окно
// оборотов, пересчёт по сроку, дайджест в общий чат), часовой пересчёт избытка
// и ТГ-день — план слота (14:00) и подъём general (16:00) в дни вт/чт. Шаги
// идемпотентны и проверяют маркеры дня в БД, поэтому после сна или рестарта
// добираются сами (см. usecase/schedule.go).
func (a *App) initDiscounts() {
	uc := a.di.DiscountsUC()
	schedule := a.di.DiscountSchedule()
	a.background("скидки: расписание (утро, час, ТГ-день)", func() { uc.Run(a.ctx, schedule) })
}

// initNotifications запускает минутный проход модуля «Уведомления»: слоты
// расписания в чаты склада/общий и в личку, догон после простоя или рестарта
// (решение владельца 08.12.2026) — маркер доставки на каждый чат, поэтому
// повторного сообщения не будет.
func (a *App) initNotifications() {
	a.background("уведомления: рассылка по расписанию", func() {
		a.di.NotificationsUC().Run(a.ctx)
	})
}

// initTableSizes запускает фоновый опрос размеров таблиц БД для метрик
// (pg_table_sizes_bytes в /metrics). Ошибки не роняют приложение: метрика
// обновится при следующем тике (раз в минуту).
func (a *App) initTableSizes() {
	pg := a.di.OrdersRepository() // пул создаётся один раз, вне ctx-функции

	a.background("опрос размеров таблиц", func() {
		refresh := func() {
			sizes, err := pg.TableSizes(a.ctx)
			if err != nil {
				slog.Info(fmt.Sprintf("опрос размеров таблиц: %v", err))
				return
			}
			metrics.SetTableSizes(sizes)
		}
		refresh()

		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()

		for {
			select {
			case <-a.ctx.Done():
				return
			case <-ticker.C:
				refresh()
			}
		}
	})
}

// initAverageSales запускает стартовую дозаливку средних продаж: товары без
// месячной истории заполняются в фоне (запросы к МС через воркерпул).
// Ошибки не роняют приложение — дозаливка идемпотентна, повторится после
// перезапуска (или при следующем сохранении/выгрузке товара).
func (a *App) initAverageSales() {
	a.di.AverageSalesUC().BackfillMissing()
}

// initStockCache прогревает кэш остатков модуля «Сроки» всем каталогом.
// Ошибка не роняет приложение (схема product_stock может быть не применена),
// но пишется в ERROR: страницы «Сроки» пусты — по логу должно быть видно,
// почему (INFO при LOG_LEVEL=ERROR/INFO не пробивается).
func (a *App) initStockCache() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	uc := a.di.StockUC()
	if err := uc.WarmUp(ctx); err != nil {
		slog.Error(fmt.Sprintf("прогрев кэша остатков: %v (страницы «Сроки» пусты; примените product_stock_schema.sql и перезапустите)", err))
		return
	}
	slog.Info(fmt.Sprintf("кэш остатков прогрет: %d товаров (страницы «Сроки»/«Шорт-лист»)", len(uc.Snapshot())))
}

// initStockFreeze запускает ежедневную уборку пар под заморозку (модуль
// «Сроки»): время — APP_STOCK_FREEZE_TIME (локальное, default 20:00). Пары со
// сроком ≤ завтра убираются из сроков, склад получает сообщение со списком на
// заморозку. Ошибки не роняют приложение — ретрай на следующем тике (спящий
// ПК, недоступная БД, отказ Telegram). Start блокируется до отмены ctx,
// поэтому идёт в фон под учётом wg.
func (a *App) initStockFreeze() {
	freezeTime := a.di.Config().StockFreezeTime

	a.background("сроки: уборка пар под заморозку", func() {
		a.di.StockUC().StartExpiryWatch(a.ctx, freezeTime)
	})
}

// initStockReport запускает ежедневный отчёт «остатки против средних продаж» в
// чат управления складом (модуль stockreport): время — APP_STOCK_REPORT_TIME
// (локальное, default 16:00). Три сообщения: нет в наличии; остаток не больше
// средней продажи за неделю; избыток (от двух недель) + позиции без истории
// продаж. Ошибки не роняют приложение — ретрай на следующем тике (недоступная
// БД, отказ Telegram). Порядок важен: запускается после initStockCache, иначе
// первый тик увидит пустой кэш остатков и отчёт «всё в норме».
func (a *App) initStockReport() {
	reportTime := a.di.Config().StockReportTime

	a.background("stockreport: отчёт по остаткам в чат управления", func() {
		a.di.StockReportUC().Start(a.ctx, reportTime)
	})
}

// initDayState запускает фоновую задачу утреннего снапшота состояний по дням
// (модуль daystate): время — APP_DAYSTATE_SNAPSHOT_TIME (локальное, default
// 09:00). Ошибки не роняют приложение — ретрай на следующем тике (спящий ПК,
// недоступная БД). Start блокируется до отмены ctx, поэтому идёт в фон под
// учётом wg: Shutdown дождётся снапшота, а не закроет пул под ним.
func (a *App) initDayState() {
	snapshotTime := a.di.Config().DayStateSnapshotTime

	a.background("daystate: утренний снапшот", func() {
		a.di.DayStateUC().Start(a.ctx, snapshotTime)
	})
}

// initSiteCheck запускает поллер модуля «Проверка сайта»: в 0 минут каждого часа
// опрос фида сайта каждые 30 секунд, обработка первого фида, составленного в
// текущем часе, расхождения — задачами в общий канал. Фид не обновился за лимит
// попыток — сообщение в чат склада и стоп до следующего часа (решение владельца,
// 29.09.2026). Без заданного адреса фида (APP_SITECHECK_FEED_URL пусто) модуль не
// запускается. Run блокируется до отмены ctx, поэтому идёт в фон под учётом wg.
func (a *App) initSiteCheck() {
	cfg := a.di.Config().SiteCheckConfig
	if cfg.FeedURL == "" {
		slog.Info("sitecheck: адрес фида не задан — модуль проверки сайта не запущен")

		return
	}

	uc := a.di.SiteCheckUC()
	a.background("sitecheck: сверка с сайтом", func() {
		if err := uc.Run(a.ctx); err != nil {
			slog.Info(fmt.Sprintf("sitecheck: поллер завершился: %v", err))
		}
	})
}

// initPrices запускает фоновый обновитель цен товаров (модуль каталога): полный
// проход по всем товарам при первом запуске и раз в календарный день (МСК),
// между ними — инкремент правок цен каждые APP_PRICES_POLL_SECONDS (10 минут).
// Запросы к МС идут через воркерпул (ретраи с бэкоффом там же): не получили после
// ретраев — тик логируется и пропускается, поллер не падает. Run блокируется до
// отмены ctx, поэтому идёт в фон под учётом wg.
func (a *App) initPrices() {
	uc := a.di.PricesPoller()
	a.background("goods: обновление цен из МС", func() {
		if err := uc.Run(a.ctx); err != nil {
			slog.Info(fmt.Sprintf("goods: обновитель цен завершился: %v", err))
		}
	})
}

// initComplaints запускает фоновые задачи модуля «Жалобы»:
//   - тикер напоминаний по дедлайнам (раз в минуту): обращения, у которых
//     наступил дедлайн и статус не «Завершено», получают уведомление в
//     common_chat, дедлайн сдвигается на сутки;
//   - long-polling поллер inline-кнопок «Получить подробности» (отвечает
//     на нажатия карточкой обращения и фотографиями).
//
// Оба переживают сбои: тикер ретраит на следующем тике, поллер логирует
// ошибки и продолжает. Без токена бота поллер не запускается.
func (a *App) initComplaints() {
	uc := a.di.ComplaintsUC()

	// Start блокируется до отмены ctx — как и поллер, идёт в фон под учётом wg.
	a.background("complaints: тикер напоминаний", func() {
		uc.Start(a.ctx)
	})
}

// initBotPoller запускает поллер бота: нажатия кнопок карточек жалоб и
// текстовые команды (сейчас /discounts — отчёт модуля скидок в чат отправителя).
//
// Поллер живёт здесь, а не внутри модуля жалоб: он ОДИН на токен (второй
// getUpdates получит 409 Conflict), а команды принадлежат разным модулям —
// иначе без жалоб не работала бы и команда скидок.
//
// Здесь же — регистрация меню команд («/» в клиентах): отдельной фоновой
// задачей, потому что поллеру ждать её незачем, а неудача меню приёму команд
// не мешает (набранный руками текст приходит и без регистрации).
func (a *App) initBotPoller() {
	token := a.di.Config().BotToken
	if token == "" {
		slog.Info("бот: поллер не запущен: токен бота не настроен")
		return
	}

	complaintsUC := a.di.ComplaintsUC()
	tasksUC := a.di.TasksUC()
	mailingUC := a.di.DiscountsUC()
	notifUC := a.di.NotificationsUC()
	// Геттер отгрузок — тоже здесь: за ним пул МС, из ctx-функции линт ругается.
	shipUC := a.di.ShipmentEnsurer()
	poller := telegram.NewPoller(token, func(ctx context.Context, cb telegram.CallbackQuery) error {
		return handleCallback(ctx, complaintsUC, tasksUC, mailingUC, notifUC, shipUC, cb)
	})
	poller.SetMessageHandler(a.botMessageHandler())

	// Нотифаер собирается ЗДЕСЬ, как и юзкейс команд: за геттером стоит
	// создание пула БД, а такая цепочка из ctx-функции не проходит линт
	// (contextcheck).
	notifier := a.di.TelegramNotifier()
	a.background("бот: меню команд", func() {
		if err := notifier.SetCommands(a.ctx, botCommands()); err != nil {
			slog.Info(fmt.Sprintf("бот: меню команд не задано: %v", err))
		}
	})

	a.background("бот: поллер апдейтов", func() {
		if err := poller.Run(a.ctx); err != nil {
			slog.Info(fmt.Sprintf("бот: поллер завершился: %v", err))
		}
	})
}

// complaintCallbackHandler — кнопки карточек жалоб (модуль «Жалобы»).
type complaintCallbackHandler interface {
	HandleDetailsButton(ctx context.Context, callbackQueryID string, chatID, complaintID int64) error
}

// taskCallbackHandler — кнопки задач (модуль «Внутренние задачи»): «✅ Отметить»
// и выбор сотрудника в списке «кто отметил».
type taskCallbackHandler interface {
	HandleDone(ctx context.Context, callbackQueryID string, chatID, messageID, taskID int64) error
	HandleWho(ctx context.Context, callbackQueryID string, chatID, messageID, taskID, employeeID int64) error
}

// notifCallbackHandler — кнопки диалога личных уведомлений (модуль
// «Уведомления»): шаги создания, список, правка и удаление.
type notifCallbackHandler interface {
	HandleCallback(ctx context.Context, cb nucase.BotCallback) error
}

// mailingCallbackHandler — кнопки модуля «Скидки»: «Пропустить рассылку» под
// живым письмом склада (рассылки не будет, скидки уходят на сайт сразу,
// позиции остаются доступными следующей рассылке) и «Переделать фото» под
// подтверждением принятого фото (фото пришло не то — запрашиваем новое).
type mailingCallbackHandler interface {
	SkipMailing(ctx context.Context, callbackQueryID string, chatID, messageID int64) error
	RedoPhoto(ctx context.Context, callbackQueryID string, chatID, messageID int64, callbackData string) error
}

// shipmentCZ2CallbackHandler — кнопки отгрузки маркированных заказов
// («Честный знак 2.0» + РефГо): «Отгрузить повторно» под ошибкой «нет кодов
// честного знака» и «Прикрепил» под сообщением «прикрепить вывод».
type shipmentCZ2CallbackHandler interface {
	HandleCZ2Retry(ctx context.Context, callbackQueryID string, chatID, messageID int64, orderID string) error
	HandleCZ2Attached(ctx context.Context, callbackQueryID string, chatID, messageID int64, orderID string) error
}

// handleCallback — диспетчер нажатий inline-кнопок бота: по префиксу данных
// кнопки нажатие уходит своему модулю. Поллер один на токен, а кнопки
// принадлежат разным модулям (жалобы, внутренние задачи, скидки, отгрузка
// маркированных заказов) — диспетчер живёт здесь, а не внутри модуля. Чужие
// данные — не наше нажатие, молчание.
func handleCallback(ctx context.Context, complaints complaintCallbackHandler, tasks taskCallbackHandler, mailing mailingCallbackHandler, notifs notifCallbackHandler, ship shipmentCZ2CallbackHandler, cb telegram.CallbackQuery) error {
	if orderID, ok := strings.CutPrefix(cb.Data, msucase.RetryCallbackPrefix); ok {
		return ship.HandleCZ2Retry(ctx, cb.ID, cb.ChatID, cb.MessageID, orderID)
	}
	if orderID, ok := strings.CutPrefix(cb.Data, msucase.AttachCallbackPrefix); ok {
		return ship.HandleCZ2Attached(ctx, cb.ID, cb.ChatID, cb.MessageID, orderID)
	}
	if cb.Data == ducase.MailingSkipCallback {
		return mailing.SkipMailing(ctx, cb.ID, cb.ChatID, cb.MessageID)
	}
	// Кнопка «Переделать фото»: данные кнопки разбирает модуль скидок — здесь
	// только префикс, чтобы не отдавать ему нажатия других модулей.
	if _, ok := ducase.ParsePhotoRedoCallback(cb.Data); ok {
		return mailing.RedoPhoto(ctx, cb.ID, cb.ChatID, cb.MessageID, cb.Data)
	}
	if complaintID, ok := cucase.ParseCallbackData(cb.Data); ok {
		return complaints.HandleDetailsButton(ctx, cb.ID, cb.ChatID, complaintID)
	}
	if nucase.IsNotificationCallback(cb.Data) {
		return notifs.HandleCallback(ctx, nucase.BotCallback{
			ID:        cb.ID,
			ChatID:    cb.ChatID,
			MessageID: cb.MessageID,
			Data:      cb.Data,
		})
	}
	if task, ok := tusecase.ParseCallbackData(cb.Data); ok {
		if task.EmployeeID == 0 {
			return tasks.HandleDone(ctx, cb.ID, cb.ChatID, cb.MessageID, task.TaskID)
		}
		return tasks.HandleWho(ctx, cb.ID, cb.ChatID, cb.MessageID, task.TaskID, task.EmployeeID)
	}
	return nil
}

// discountsCommand — имя бот-команды отчёта по скидкам в меню клиентов.
// Telegram принимает в именах команд только строчные латинские буквы, цифры и
// подчёркивание: кириллическое «/скидки» в меню «/» не попадает и тапом не
// набирается — отсюда латинское имя, а русское название живёт в описании.
// Набранный руками «/скидки» при этом доходит до бота и разбирается
// (discountsAliasRU): в меню кириллицы нет, но текст приходит дословно.
const discountsCommand = "discounts"

// discountsAliasRU — русское написание команды скидок. Telegram не пускает
// кириллицу в имена команд (см. discountsCommand), но текст сообщения Bot API
// отдаёт дословно — серверной фильтрации «правильных» команд нет, поэтому
// набранное руками «/скидки» доходит до обработчика и должно отвечать.
const discountsAliasRU = "скидки"

// isStartCommand — сообщение начинает диалог личных уведомлений. В группах
// Telegram присылает «/start@botname» — суффикс с именем бота тоже наш.
func isStartCommand(text string) bool {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return false
	}
	cmd := fields[0]
	if cmd == "/start" {
		return true
	}
	return strings.HasPrefix(cmd, "/start@")
}

// srokiCommand — имя бот-команды сроков годности в заказе. Как и у скидок,
// имя латиницей: кириллическое «/сроки» в меню «/» не попадает и тапом не
// набирается, поэтому в описании стоит русское название, а русское написание
// команды принимает разбор (srokiAliasRU).
const srokiCommand = "sroki"

// srokiAliasRU — русское написание команды сроков годности: «/сроки 19379»
// отвечает так же, как «/sroki 19379» (почему это возможно — discountsAliasRU).
const srokiAliasRU = "сроки"

// botCommands — меню команд бота (кнопка «/» в клиентах Telegram).
//
// setMyCommands замещает список ЦЕЛИКОМ, поэтому здесь лежит полный перечень
// команд всех модулей (не «добавка» одной), и он же — источник имён для разбора
// сообщений: имя в меню и в isDiscountsCommand обязаны совпадать, иначе команда
// будет видна, но не отвечает (проверка — TestBotCommandsMatchParser).
//
// В именах — только латиница (требование Telegram), поэтому русское написание
// команд в меню попасть не может: оно названо в описаниях, чтобы менеджеры
// знали, что набирать руками можно и по-русски.
func botCommands() []telegram.BotCommand {
	return []telegram.BotCommand{
		{
			Command:     discountsCommand,
			Description: "Актуальный отчёт по скидкам (набирается и как /скидки)",
		},
		{
			Command:     srokiCommand,
			Description: "Сроки годности в заказе: /sroki 19379 (и /сроки 19379)",
		},
	}
}

// botMessageHandler — обработчик сообщений бота: /discounts (и /скидки) —
// отчёт по скидкам (тот же текст, что в дайджест 09:00), /sroki <номер>
// (и /сроки <номер>) — сроки годности подобранных единиц заказа; оба отвечают в
// чат отправителя. Фото от склада — ответ на запрос позиции живой рассылки
// (reply_to_message): модуль скидок держит file_id в памяти до публикации.
// Чужие сообщения игнорируются: отвечать на них — дело других модулей.
//
// Юзкейс собирается ЗДЕСЬ, до подписки обработчика: за ленивым геттером стоит
// создание пула БД (context.Background() внутри NewPGClient), а такая цепочка
// из ctx-функции не проходит линт (contextcheck). Контекст команды уходит в
// ReplyDigest на каждом вызове.
func (a *App) botMessageHandler() func(context.Context, telegram.Message) error {
	discountsUC := a.di.DiscountsUC()
	msOrdersUC := a.di.MSOrdersUC()
	notifUC := a.di.NotificationsUC()

	return func(ctx context.Context, msg telegram.Message) error {
		if msg.PhotoFileID != "" {
			return discountsUC.HandlePhoto(ctx, msg.ChatID, msg.ReplyToMessageID, msg.PhotoFileID)
		}
		// /start — личные уведомления: в личке приветствие с кнопками, в
		// группах молчание (решение владельца 08.12.2026).
		if isStartCommand(msg.Text) {
			if !msg.IsPrivate {
				// В группах и каналах /start молчит: личные уведомления
				// ставятся только в личке бота (решение владельца 08.12.2026).
				return nil
			}

			return notifUC.HandleStart(ctx, msg.ChatID)
		}
		// Диалог личных уведомлений ждёт текст или время — забираем сообщение
		// себе, иначе оно ушло бы в разбор команд.
		if handled, err := notifUC.HandleText(ctx, msg.ChatID, msg.Text); handled {
			return err
		}
		if isDiscountsCommand(msg.Text) {
			return discountsUC.ReplyDigest(ctx, msg.ChatID)
		}
		if isSrokiCommand(msg.Text) {
			return msOrdersUC.ReplyShelfLife(ctx, msg.ChatID, commandArg(msg.Text))
		}

		return nil
	}
}

// isDiscountsCommand — «/discounts» или русское «/скидки» с необязательным
// адресом бота и хвостом («/discounts@warehouse_bot», «/скидки ?»).
func isDiscountsCommand(text string) bool {
	cmd := commandOf(text)

	return cmd == discountsCommand || cmd == discountsAliasRU
}

// isSrokiCommand — «/sroki» или русское «/сроки» с необязательным адресом
// бота; номер заказа — в хвосте сообщения («/sroki 19379», «/сроки@whHlpr_bot
// 19379»).
func isSrokiCommand(text string) bool {
	cmd := commandOf(text)

	return cmd == srokiCommand || cmd == srokiAliasRU
}

// commandArg — хвост сообщения после имени команды (аргумент команды) без
// ведущих пробелов; пусто — аргумента нет.
func commandArg(text string) string {
	trimmed := strings.TrimSpace(text)
	if i := strings.IndexAny(trimmed, " \n	"); i >= 0 {
		return strings.TrimSpace(trimmed[i+1:])
	}

	return ""
}

// commandOf — имя бот-команды из текста сообщения: первое слово, приведённое к
// нижнему регистру, без ведущего слэша и без адреса бота. Без слэша — пустая
// строка: «discounts» обычным словом в чате командой не считается, иначе бот
// отвечал бы отчётом на любое упоминание слова.
func commandOf(text string) string {
	word := strings.ToLower(strings.TrimSpace(text))
	if i := strings.IndexAny(word, " \n	"); i >= 0 {
		word = word[:i]
	}

	word, ok := strings.CutPrefix(word, "/")
	if !ok {
		return ""
	}
	if i := strings.Index(word, "@"); i >= 0 {
		word = word[:i]
	}

	return word
}

// initReturns запускает наблюдатель журнала действий МС (модуль returns:
// «Возврат в продажу»): раз в минуту опрос audit с курсора, уведомления в
// чат склада. Run живёт до завершения процесса: ошибки тиков логируются
// внутри и не роняют приложение (следующий тик повторит). Без
// MSAPI_CANCELLED_STATE_ID перевод заказов в «Отменён» не отслеживается
// (предупреждение в логе модуля) — удаления позиций работают.
func (a *App) initReturns() {
	uc := a.di.ReturnsUC()
	a.background("returns: наблюдатель журнала", func() {
		if err := uc.Run(a.ctx); err != nil {
			slog.Info(fmt.Sprintf("returns: наблюдатель завершился: %v", err))
		}
	})
}

// initMSOrders запускает суточную чистку журнала подбора (модуль msorders):
// поллера у модуля нет, а журналу нужна задача по возрасту строк — номер заказа
// в МС начинается заново каждый год, и прошлогодний тёзка не должен попадаться
// в ответе на /sroki. Срок хранения — PICKJOURNAL_RETENTION_DAYS (180 дней).
func (a *App) initMSOrders() {
	uc := a.di.MSOrdersUC()
	a.background("msorders: чистка журнала подбора", func() { uc.RunShelfLifeCleanup(a.ctx) })
}

// initReserveWatch запускает наблюдатель резервов заказов (модуль
// reservewatch: «Контроль резервов»): раз в минуту лист заказов в рабочих
// статусах с плановой отгрузкой в окне, сверка reserve == quantity по
// позициям, уведомления в чат склада с кнопкой «Подобрать». Run живёт до
// завершения процесса: ошибки тиков логируются внутри и не роняют
// приложение (следующий тик повторит). Без MSAPI_RESERVEWATCH_STATES модуль
// не запускается (статусы окна не заданы).
func (a *App) initReserveWatch() {
	uc := a.di.ReserveWatchUC()
	if len(a.di.Config().ReserveWatchStates) == 0 {
		slog.Info("reservewatch: не запущен: MSAPI_RESERVEWATCH_STATES не задан")
		return
	}
	a.background("reservewatch: наблюдатель резервов", func() {
		if err := uc.Run(a.ctx); err != nil {
			slog.Info(fmt.Sprintf("reservewatch: наблюдатель завершился: %v", err))
		}
	})
}

func (a *App) initHTTPServer() {
	a.httpServer = &http.Server{
		Addr:              config.NewConfig().HTTPAddress,
		Handler:           metrics.Middleware(a.di.MUX()),
		ReadHeaderTimeout: 2 * time.Second,
	}
}
