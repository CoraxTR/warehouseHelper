package client

import (
	"encoding/json"
	"strings"
	"testing"
)

// AttachTrackingCodes вставляет коды маркировки в строки шаблона по uuid
// товара; строки без наших товаров не трогает, пустой набор кодов шаблон не
// меняет.
func TestAttachTrackingCodes(t *testing.T) {
	tmpl := json.RawMessage(`{"positions":{"rows":[
		{"assortment":{"meta":{"href":"https://api.moysklad.ru/api/remap/1.2/entity/product/p-1"}},"quantity":1},
		{"assortment":{"meta":{"href":"https://api.moysklad.ru/api/remap/1.2/entity/product/p-2"}},"quantity":2},
		{"assortment":{"meta":{"href":"https://api.moysklad.ru/api/remap/1.2/entity/product/p-3"}},"quantity":1}
	]}}`)

	out, err := AttachTrackingCodes(tmpl, map[string][]string{
		"p-1": {"0104620018540563215KiSsk"},
		"p-2": {"0100810020931822215U6gY2?N-mQUA", "0100810020931822215TkkYiNbInt=o"},
	})
	if err != nil {
		t.Fatalf("AttachTrackingCodes: %v", err)
	}

	var doc struct {
		Positions struct {
			Rows []struct {
				TrackingCodes []MSTrackingCode `json:"trackingCodes"`
			} `json:"rows"`
		} `json:"positions"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("разбор результата: %v", err)
	}
	if len(doc.Positions.Rows) != 3 {
		t.Fatalf("строк %d, want 3", len(doc.Positions.Rows))
	}
	if len(doc.Positions.Rows[0].TrackingCodes) != 1 || doc.Positions.Rows[0].TrackingCodes[0].CIS != "0104620018540563215KiSsk" {
		t.Errorf("строка 1: %+v", doc.Positions.Rows[0].TrackingCodes)
	}
	if len(doc.Positions.Rows[1].TrackingCodes) != 2 {
		t.Errorf("строка 2: %+v", doc.Positions.Rows[1].TrackingCodes)
	}
	if len(doc.Positions.Rows[2].TrackingCodes) != 0 {
		t.Errorf("строка 3 (чужой товар): %+v", doc.Positions.Rows[2].TrackingCodes)
	}

	// Без кодов шаблон уходит как есть, байт в байт.
	same, err := AttachTrackingCodes(tmpl, nil)
	if err != nil {
		t.Fatalf("AttachTrackingCodes(nil): %v", err)
	}
	if string(same) != string(tmpl) {
		t.Errorf("шаблон изменён без кодов")
	}

	// Битая основа — ошибка, а не молчаливая отгрузка без кодов.
	if _, err := AttachTrackingCodes(json.RawMessage(`не json`), map[string][]string{"p-1": {"x"}}); err == nil {
		t.Error("битый шаблон принят без ошибки")
	}
}

// MSDemandPosition.ProductID берёт uuid товара из meta.href.
func TestDemandPositionProductID(t *testing.T) {
	p := MSDemandPosition{}
	p.Assortment.Meta.Href = "https://api.moysklad.ru/api/remap/1.2/entity/product/abc-123"

	if got := p.ProductID(); got != "abc-123" {
		t.Errorf("ProductID = %q, want abc-123", got)
	}
	if !strings.HasPrefix(p.Assortment.Meta.Href, "https://") {
		t.Error("href потерян")
	}
}
