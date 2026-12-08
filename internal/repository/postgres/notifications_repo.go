package postgres

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"warehouseHelper/internal/domain"
)

// Модуль «Уведомления»: методы на общем PGClient с префиксом Notification.
// days хранится строкой «1,5,20» — разбор/сборка здесь, чтобы домен и
// usecase работали только со списком чисел и не зависели от pgx-кодеков.

// notificationColumns — колонки notifications в порядке SELECT/Scan.
const notificationColumns = `n.id, n.scope, n.owner_chat_id, n.owner_name, n.text,
	n.kind, n.at_time, n.days, n.run_date, n.created_at`

// CreateNotification создаёт уведомление с получателями в одной транзакции.
// sentAt — начальный маркер доставки для каждого получателя: им закрывается
// сегодняшний слот, если время уже прошло (иначе новое уведомление выстрелило
// бы сразу после создания).
func (pg *PGClient) CreateNotification(ctx context.Context, n domain.Notification, sentAt time.Time) (int64, error) {
	tx, err := pg.Pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin notification tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var id int64
	if err := tx.QueryRow(ctx,
		`INSERT INTO notifications (scope, owner_chat_id, owner_name, text, kind, at_time, days, run_date)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id`,
		string(n.Scope), n.OwnerChatID, n.OwnerName, n.Text, string(n.Kind), n.AtTime, encodeDays(n.Days), runDateValue(n.RunDate),
	).Scan(&id); err != nil {
		return 0, fmt.Errorf("insert notification: %w", err)
	}

	for _, t := range n.Targets {
		if _, err := tx.Exec(ctx,
			`INSERT INTO notification_targets (notification_id, chat_key, last_sent_at)
			 VALUES ($1, $2, $3)
			 ON CONFLICT (notification_id, chat_key) DO NOTHING`,
			id, string(t.Key), sentAt,
		); err != nil {
			return 0, fmt.Errorf("insert notification target %s: %w", t.Key, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit notification %d: %w", id, err)
	}
	return id, nil
}

// UpdateNotification обновляет поля уведомления и состав получателей. Маркер
// доставки уже известных получателей СОХРАНЯЕТСЯ (правка текста не должна
// переотправлять сегодняшнее), новый получатель получает sentAt — сегодняшний
// слот у него считается закрытым.
func (pg *PGClient) UpdateNotification(ctx context.Context, n domain.Notification, sentAt time.Time) error {
	tx, err := pg.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin notification tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx,
		`UPDATE notifications
		SET text = $2, kind = $3, at_time = $4, days = $5, run_date = $6
		WHERE id = $1`,
		n.ID, n.Text, string(n.Kind), n.AtTime, encodeDays(n.Days), runDateValue(n.RunDate),
	)
	if err != nil {
		return fmt.Errorf("update notification %d: %w", n.ID, err)
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrNotificationNotFound
	}

	if _, err := tx.Exec(ctx, `DELETE FROM notification_targets WHERE notification_id = $1`, n.ID); err != nil {
		return fmt.Errorf("clear notification targets %d: %w", n.ID, err)
	}
	for _, t := range n.Targets {
		mark := t.LastSentAt
		if mark.IsZero() {
			mark = sentAt
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO notification_targets (notification_id, chat_key, last_sent_at)
			 VALUES ($1, $2, $3)`,
			n.ID, string(t.Key), mark,
		); err != nil {
			return fmt.Errorf("insert notification target %s: %w", t.Key, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit notification %d: %w", n.ID, err)
	}
	return nil
}

// DeleteNotification удаляет уведомление; получатели уходят каскадом.
// Отсутствие строки не ошибка.
func (pg *PGClient) DeleteNotification(ctx context.Context, id int64) error {
	if _, err := pg.Pool.Exec(ctx, `DELETE FROM notifications WHERE id = $1`, id); err != nil {
		return fmt.Errorf("delete notification %d: %w", id, err)
	}
	return nil
}

// MarkTargetSent записывает момент успешной доставки уведомления в чат.
func (pg *PGClient) MarkTargetSent(ctx context.Context, id int64, key domain.NotifTarget, at time.Time) error {
	if _, err := pg.Pool.Exec(ctx,
		`UPDATE notification_targets SET last_sent_at = $3 WHERE notification_id = $1 AND chat_key = $2`,
		id, string(key), at,
	); err != nil {
		return fmt.Errorf("mark notification %d target %s: %w", id, key, err)
	}
	return nil
}

// GetNotification возвращает уведомление с получателями; нет строки — (nil, nil).
func (pg *PGClient) GetNotification(ctx context.Context, id int64) (*domain.Notification, error) {
	list, err := pg.queryNotifications(ctx, `WHERE n.id = $1`, id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		//nolint:nilnil // контракт порта: нет строки — (nil, nil), как у GetTask
		return nil, nil
	}
	return &list[0], nil
}

// ListNotifications — уведомления области видимости: shared (ownerChatID = 0) —
// все общие, personal — только владельца. Свежие сверху.
func (pg *PGClient) ListNotifications(ctx context.Context, scope domain.NotifScope, ownerChatID int64) ([]domain.Notification, error) {
	if scope == domain.NotifScopePersonal {
		return pg.queryNotifications(ctx, `WHERE n.scope = $1 AND n.owner_chat_id = $2`,
			string(scope), ownerChatID)
	}
	return pg.queryNotifications(ctx, `WHERE n.scope = $1`, string(scope))
}

// ListAllNotifications — все уведомления: проход планировщика (и общие, и
// личные). Отбор по расписанию делает домен, репозиторий только отдаёт строки.
func (pg *PGClient) ListAllNotifications(ctx context.Context) ([]domain.Notification, error) {
	return pg.queryNotifications(ctx, "")
}

// queryNotifications — выборка уведомлений одним запросом с получателями
// (LEFT JOIN) и сборкой строк в памяти: получателей не больше трёх, отдельный
// запрос на каждого не нужен.
func (pg *PGClient) queryNotifications(ctx context.Context, where string, args ...any) ([]domain.Notification, error) {
	rows, err := pg.Pool.Query(ctx,
		`SELECT `+notificationColumns+`, t.chat_key, t.last_sent_at
		 FROM notifications n
		 LEFT JOIN notification_targets t ON t.notification_id = n.id
		 `+where+`
		 ORDER BY n.id DESC, t.chat_key`, args...)
	if err != nil {
		return nil, fmt.Errorf("query notifications: %w", err)
	}
	defer rows.Close()

	list := make([]domain.Notification, 0)
	for rows.Next() {
		var (
			n        domain.Notification
			scope    string
			kind     string
			days     string
			runDate  *time.Time
			chatKey  *string
			lastSent *time.Time
		)
		if err := rows.Scan(&n.ID, &scope, &n.OwnerChatID, &n.OwnerName, &n.Text,
			&kind, &n.AtTime, &days, &runDate, &n.CreatedAt, &chatKey, &lastSent); err != nil {
			return nil, fmt.Errorf("scan notification: %w", err)
		}
		n.Scope = domain.NotifScope(scope)
		n.Kind = domain.NotifKind(kind)
		n.Days = decodeDays(days)
		n.RunDate = runDate

		if len(list) == 0 || list[len(list)-1].ID != n.ID {
			list = append(list, n)
		}
		if chatKey != nil && lastSent != nil {
			row := &list[len(list)-1]
			row.Targets = append(row.Targets, domain.NotifTargetState{
				Key:        domain.NotifTarget(*chatKey),
				LastSentAt: *lastSent,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows notifications: %w", err)
	}
	return list, nil
}

// runDateValue — дата разового уведомления для pgx: nil остаётся NULL, время
// обрезается до дня (колонка DATE время всё равно теряет).
func runDateValue(d *time.Time) *time.Time {
	if d == nil {
		return nil
	}
	day := domain.DateOnly(*d)

	return &day
}

// encodeDays — список чисел в строку «1,5,20» (пустой список — пустая строка).
func encodeDays(days []int) string {
	parts := make([]string, 0, len(days))
	for _, d := range days {
		parts = append(parts, strconv.Itoa(d))
	}
	return strings.Join(parts, ",")
}

// decodeDays — строка «1,5,20» в список чисел. Мусор в строке пропускается:
// значение пишет только этот репозиторий.
func decodeDays(s string) []int {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		v, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || v < 1 {
			continue
		}
		out = append(out, v)
	}
	return out
}
