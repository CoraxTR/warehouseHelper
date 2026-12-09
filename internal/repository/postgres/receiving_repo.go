package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"warehouseHelper/internal/receiving"
)

// barcodeRefColumns — колонки связки «внешний код → товар» в порядке Scan
// scanBarcodeRef. p.internal_code по схеме products nullable (код МС не задан) —
// читается через *string, см. scanBarcodeRef.
const barcodeRefColumns = `psb.external_code, psb.product_id, p.name, p.internal_code, p.uom`

// scanBarcodeRef сканирует строку barcodeRefColumns в receiving.BarcodeRef.
//
// nullable TEXT-колонка p.internal_code читается через *string: pgx не кладёт
// NULL в string, а у товара без кода МС в БД именно NULL. Пустая строка =
// «кода нет» (textValue). Weighted считается здесь же — по uom товара.
func scanBarcodeRef(row pgx.Row) (receiving.BarcodeRef, error) {
	var (
		b            receiving.BarcodeRef
		internalCode *string
		uom          string
	)
	if err := row.Scan(&b.ExternalCode, &b.ProductID, &b.ProductName, &internalCode, &uom); err != nil {
		return receiving.BarcodeRef{}, err
	}
	b.InternalCode = textValue(internalCode)
	b.Weighted = weightedUOM(uom)

	return b, nil
}

// LoadSupplierBarcodes возвращает все связки «внешний код → товар» поставщика
// с данными товаров (виджет поставщика и кеш приёмки).
func (pg *PGClient) LoadSupplierBarcodes(ctx context.Context, supplierID string) ([]receiving.BarcodeRef, error) {
	rows, err := pg.Pool.Query(ctx, `
        SELECT `+barcodeRefColumns+`
        FROM product_supplier_barcodes psb
        JOIN products p ON p.id = psb.product_id
        WHERE psb.supplier_id = $1
        ORDER BY psb.external_code
    `, supplierID)
	if err != nil {
		return nil, fmt.Errorf("load supplier barcodes %s: %w", supplierID, err)
	}
	defer rows.Close()

	out := make([]receiving.BarcodeRef, 0)
	for rows.Next() {
		b, err := scanBarcodeRef(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return out, nil
}

// GetSupplierBarcode возвращает одну связку. Если нет — (nil, nil).
//
//nolint:nilnil // контракт репозитория: (nil, nil) = связка не найдена
func (pg *PGClient) GetSupplierBarcode(ctx context.Context, supplierID, externalCode string) (*receiving.BarcodeRef, error) {
	row := pg.Pool.QueryRow(ctx, `
        SELECT `+barcodeRefColumns+`
        FROM product_supplier_barcodes psb
        JOIN products p ON p.id = psb.product_id
        WHERE psb.supplier_id = $1 AND psb.external_code = $2
    `, supplierID, externalCode)

	b, err := scanBarcodeRef(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}

		return nil, err
	}

	return &b, nil
}

// SaveSupplierBarcode сохраняет связку (UPSERT: повторное добавление того же
// кода обновляет товар).
func (pg *PGClient) SaveSupplierBarcode(ctx context.Context, supplierID, externalCode, productID string) error {
	if _, err := pg.Pool.Exec(ctx, `
        INSERT INTO product_supplier_barcodes (supplier_id, external_code, product_id)
        VALUES ($1, $2, $3)
        ON CONFLICT (supplier_id, external_code) DO UPDATE SET product_id = EXCLUDED.product_id
    `, supplierID, externalCode, productID); err != nil {
		return fmt.Errorf("upsert supplier barcode %q: %w", externalCode, err)
	}

	return nil
}

// DeleteSupplierBarcode удаляет связку.
func (pg *PGClient) DeleteSupplierBarcode(ctx context.Context, supplierID, externalCode string) error {
	if _, err := pg.Pool.Exec(ctx, `
        DELETE FROM product_supplier_barcodes
        WHERE supplier_id = $1 AND external_code = $2
    `, supplierID, externalCode); err != nil {
		return fmt.Errorf("delete supplier barcode %q: %w", externalCode, err)
	}

	return nil
}

// CountSupplierProductCodes возвращает, сколько кодов этого товара осталось
// у поставщика (для решения о сносе тегов вики).
func (pg *PGClient) CountSupplierProductCodes(ctx context.Context, supplierID, productID string) (int, error) {
	var n int

	if err := pg.Pool.QueryRow(ctx, `
        SELECT count(*)
        FROM product_supplier_barcodes
        WHERE supplier_id = $1 AND product_id = $2
    `, supplierID, productID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count supplier product codes %s/%s: %w", supplierID, productID, err)
	}

	return n, nil
}

// LoadProductSupplierIDs возвращает id поставщиков, у которых есть внешний код
// этого товара (обратный поиск по product_supplier_barcodes): из него каталог
// берёт список поставщиков в вариантах заказа товара.
func (pg *PGClient) LoadProductSupplierIDs(ctx context.Context, productID string) ([]string, error) {
	rows, err := pg.Pool.Query(ctx, `
        SELECT DISTINCT supplier_id
        FROM product_supplier_barcodes
        WHERE product_id = $1
        ORDER BY supplier_id
    `, productID)
	if err != nil {
		return nil, fmt.Errorf("load product suppliers %s: %w", productID, err)
	}
	defer rows.Close()

	out := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return out, nil
}

// weightedUOM — весовой ли товар по единице измерения (тип учёта из uom).
// Именно по единице, а не по полю: в МС тип учёта задаётся UOM.
func weightedUOM(uom string) bool {
	switch strings.ToLower(strings.TrimSpace(uom)) {
	case "кг", "г", "т":
		return true
	default:
		return false
	}
}

// LoadCatalogProductsByCodes возвращает товары каталога по внутренним кодам
// (для резолва внутренних штрих-кодов 29/33; имя с префиксом Catalog, чтобы
// не конфликтовать со stock.LoadProductsByCodes — другой тип результата).
func (pg *PGClient) LoadCatalogProductsByCodes(ctx context.Context, codes []string) (map[string]receiving.ProductRef, error) {
	out := make(map[string]receiving.ProductRef, len(codes))
	if len(codes) == 0 {
		return out, nil
	}

	rows, err := pg.Pool.Query(ctx, `
        SELECT id, internal_code, name, uom
        FROM products
        WHERE internal_code = ANY($1)
    `, codes)
	if err != nil {
		return nil, fmt.Errorf("load products by codes: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			ref receiving.ProductRef
			uom string
		)
		if err := rows.Scan(&ref.ProductID, &ref.InternalCode, &ref.Name, &uom); err != nil {
			return nil, err
		}
		ref.Weighted = weightedUOM(uom)
		out[ref.InternalCode] = ref
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return out, nil
}

// LoadProductShelfLife — общий срок годности товаров (products.shelf_life) и
// признак недельного ряда оборота по id товаров отчёта: по ним финал приёмки
// считает процент остатка срока и имитацию избытка. Товары без заданного срока
// (shelf_life IS NULL) в карту не попадают — процента у них нет.
func (pg *PGClient) LoadProductShelfLife(ctx context.Context, productIDs []string) (map[string]receiving.ProductShelfLife, error) {
	out := make(map[string]receiving.ProductShelfLife, len(productIDs))
	if len(productIDs) == 0 {
		return out, nil
	}

	rows, err := pg.Pool.Query(ctx, `
        SELECT id, shelf_life, track_weekly
        FROM products
        WHERE id = ANY($1) AND shelf_life IS NOT NULL
    `, productIDs)
	if err != nil {
		return nil, fmt.Errorf("load product shelf life: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			id     string
			life   receiving.ProductShelfLife
			days   int16
			weekly bool
		)
		if err := rows.Scan(&id, &days, &weekly); err != nil {
			return nil, err
		}
		life.ShelfLife = &days
		life.TrackWeekly = weekly
		out[id] = life
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return out, nil
}

// LoadCatalogAllRefs возвращает все товары каталога с внутренними кодами
// (для кеша страницы приёмки).
func (pg *PGClient) LoadCatalogAllRefs(ctx context.Context) ([]receiving.ProductRef, error) {
	rows, err := pg.Pool.Query(ctx, `
        SELECT id, internal_code, name, uom
        FROM products
        WHERE internal_code <> ''
        ORDER BY name
    `)
	if err != nil {
		return nil, fmt.Errorf("load catalog refs: %w", err)
	}
	defer rows.Close()

	out := make([]receiving.ProductRef, 0)
	for rows.Next() {
		var (
			ref receiving.ProductRef
			uom string
		)
		if err := rows.Scan(&ref.ProductID, &ref.InternalCode, &ref.Name, &uom); err != nil {
			return nil, err
		}
		ref.Weighted = weightedUOM(uom)
		out = append(out, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return out, nil
}
