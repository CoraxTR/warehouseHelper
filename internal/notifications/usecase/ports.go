// Швы модуля «Уведомления»: что сценариям нужно от внешнего мира. Данные —
// repository/postgres (владелец записи — этот модуль), отправка — 
// telegram.Notifier, связка — di.go. Своих часов юзкейс не заводит в БД:
// маркер доставки пишется моментом слота, а не моментом тика.
package usecase

import (
	"context"
	"time"

	"warehouseHelper/internal/domain"
)

// Repository — данные модуля: уведомления и маркеры доставки по получателям.
type Repository interface {
	// CreateNotification создаёт уведомление с получателями; sentAt — маркер,
	// которым закрывается уже прошедший сегодняшний слот.
	CreateNotification(ctx context.Context, n domain.Notification, sentAt time.Time) (int64, error)
	// UpdateNotification обновляет поля и состав получателей; маркеры уже
	// известных получателей сохраняются, новый получатель получает sentAt.
	UpdateNotification(ctx context.Context, n domain.Notification, sentAt time.Time) error
	DeleteNotification(ctx context.Context, id int64) error
	// GetNotification — уведомление по id; нет строки — (nil, nil).
	GetNotification(ctx context.Context, id int64) (*domain.Notification, error)
	// ListNotifications — уведомления области видимости: personal — только
	// владельца ownerChatID, shared — все.
	ListNotifications(ctx context.Context, scope domain.NotifScope, ownerChatID int64) ([]domain.Notification, error)
	// ListAllNotifications — все уведомления: проход планировщика.
	ListAllNotifications(ctx context.Context) ([]domain.Notification, error)
	// MarkTargetSent — записать момент успешной доставки в чат.
	MarkTargetSent(ctx context.Context, id int64, key domain.NotifTarget, at time.Time) error
}

// Notifier — телеграм-шов уведомлений (реализация: telegram.Notifier).
type Notifier interface {
	// Connected — чат подключён в конфиге (пустой токен или chat_id — нет).
	Connected(key domain.NotifTarget) bool
	// Send отправляет текст в чат: склад/общий — из конфига, dm — в личку
	// владельца ownerChatID. Ошибка — доставка повторится следующим тиком.
	Send(ctx context.Context, key domain.NotifTarget, ownerChatID int64, text string) error
}
