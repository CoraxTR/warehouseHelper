package cz2

import "warehouseHelper/internal/cz2/marking"

// CIS — код маркировки в «коротком» виде для МойСклада: 01+GTIN+21+серийник
// (без хвоста 91/92/93) — формат, который МС принимает в trackingCodes[].cis.
// Пустая строка — если в строке нет полей 01 и 21.
func (c Code) CIS() string {
	return marking.CIS(c.Code)
}
