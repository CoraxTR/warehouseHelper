package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"warehouseHelper/internal/cz2"
)

// SaveCZ2Codes сохраняет заказ (uuid + номер) и коды его позиций («Честный
// знак 2.0») в одной транзакции. Заказ ищется по номеру (name): повторное
// сохранение дополняет его коды. Возвращает, сколько кодов реально добавлено:
// повторный скан того же кода в том же заказе — не ошибка и не дубль.
func (pg *PGClient) SaveCZ2Codes(ctx context.Context, orderID, orderName string, codes []cz2.Code) (int, error) {
	tx, err := pg.Pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin cz2 tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var id int64
	err = tx.QueryRow(ctx,
		`INSERT INTO cz2_orders (order_uuid, order_name) VALUES ($1, $2)
		 ON CONFLICT (order_name) DO UPDATE SET order_uuid = EXCLUDED.order_uuid
		 RETURNING id`,
		orderID, orderName,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("upsert cz2 order %q: %w", orderName, err)
	}

	saved := 0
	for _, c := range codes {
		tag, err := tx.Exec(ctx,
			`INSERT INTO cz2_codes (order_id, product_id, product_name, code)
			 VALUES ($1, $2, $3, $4)
			 ON CONFLICT (order_id, code) DO NOTHING`,
			id, c.ProductID, c.ProductName, c.Code,
		)
		if err != nil {
			return 0, fmt.Errorf("insert cz2 code %q: %w", c.Code, err)
		}
		if tag.RowsAffected() > 0 {
			saved++
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit cz2 order %q: %w", orderName, err)
	}

	return saved, nil
}

// CZ2CodesByOrderName — сохранённые коды заказа по его номеру (name), в
// порядке добавления. Пустой результат — заказа с кодами нет.
func (pg *PGClient) CZ2CodesByOrderName(ctx context.Context, orderName string) ([]cz2.Code, error) {
	rows, err := pg.Pool.Query(ctx,
		`SELECT c.product_id, c.product_name, c.code
		 FROM cz2_codes c
		 JOIN cz2_orders o ON o.id = c.order_id
		 WHERE o.order_name = $1
		 ORDER BY c.id`,
		orderName,
	)
	if err != nil {
		return nil, fmt.Errorf("query cz2 codes %q: %w", orderName, err)
	}
	defer rows.Close()

	codes := make([]cz2.Code, 0)
	for rows.Next() {
		var c cz2.Code
		if err := rows.Scan(&c.ProductID, &c.ProductName, &c.Code); err != nil {
			return nil, fmt.Errorf("scan cz2 code: %w", err)
		}
		codes = append(codes, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows cz2 codes: %w", err)
	}

	return codes, nil
}

// CZ2CodesByOrderUUID — коды заказа по uuid заказа МойСклада (так заказ
// находит отгрузка РефГо: uuid у неё есть из экспорта).
func (pg *PGClient) CZ2CodesByOrderUUID(ctx context.Context, orderUUID string) ([]cz2.Code, error) {
	rows, err := pg.Pool.Query(ctx, `SELECT c.product_id, c.product_name, c.code
		FROM cz2_codes c
		 JOIN cz2_orders o ON o.id = c.order_id
		 WHERE o.order_uuid = $1
		 ORDER BY c.id`,
		orderUUID,
	)
	if err != nil {
		return nil, fmt.Errorf("query cz2 codes by uuid %q: %w", orderUUID, err)
	}
	defer rows.Close()

	codes := make([]cz2.Code, 0)
	for rows.Next() {
		var c cz2.Code
		if err := rows.Scan(&c.ProductID, &c.ProductName, &c.Code); err != nil {
			return nil, fmt.Errorf("scan cz2 code: %w", err)
		}
		codes = append(codes, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows cz2 codes by uuid: %w", err)
	}

	return codes, nil
}

// SaveCZ2ShipNotice — сохранить (или перезаписать) уведомление «нет кодов ЧЗ»
// по заказу: одно на заказ, хранит имя/номер РефГо и сообщение в чате.
func (pg *PGClient) SaveCZ2ShipNotice(ctx context.Context, n cz2.ShipNotice) error {
	_, err := pg.Pool.Exec(ctx, `INSERT INTO cz2_ship_notices
		(order_id, order_name, refgo_number, chat_id, message_id)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (order_id) DO UPDATE SET
			order_name = EXCLUDED.order_name,
			refgo_number = EXCLUDED.refgo_number,
			chat_id = EXCLUDED.chat_id,
			message_id = EXCLUDED.message_id`,
		n.OrderID, n.OrderName, n.RefgoNumber, n.ChatID, n.MessageID,
	)
	if err != nil {
		return fmt.Errorf("save cz2 ship notice %s: %w", n.OrderID, err)
	}

	return nil
}

// CZ2ShipNotice — уведомление «нет кодов ЧЗ» по заказу (окно с кнопкой
// «Отгрузить повторно»). found=false — уведомления нет.
func (pg *PGClient) CZ2ShipNotice(ctx context.Context, orderID string) (cz2.ShipNotice, bool, error) {
	var n cz2.ShipNotice
	err := pg.Pool.QueryRow(ctx, `SELECT order_id, order_name, refgo_number, chat_id, message_id
		FROM cz2_ship_notices WHERE order_id = $1`, orderID).
		Scan(&n.OrderID, &n.OrderName, &n.RefgoNumber, &n.ChatID, &n.MessageID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return cz2.ShipNotice{}, false, nil
		}

		return cz2.ShipNotice{}, false, fmt.Errorf("query cz2 ship notice %q: %w", orderID, err)
	}

	return n, true, nil
}

// DeleteCZ2ShipNotice — убрать уведомление по заказу (отгрузка получилась).
func (pg *PGClient) DeleteCZ2ShipNotice(ctx context.Context, orderID string) error {
	_, err := pg.Pool.Exec(ctx, `DELETE FROM cz2_ship_notices WHERE order_id = $1`, orderID)
	if err != nil {
		return fmt.Errorf("delete cz2 ship notice %s: %w", orderID, err)
	}

	return nil
}
