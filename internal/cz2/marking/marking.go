// Package marking — разбор и сборка GS1-строк кодов маркировки «Честный
// знак» и печать DataMatrix. Логика сверена на стенде (cz-scan, 16.12.2026,
// символ принимался приложением «Честный знак»):
//
//   - символ GS1: ведущий FNC1 (кодовое слово 232) + данные; внутренние
//     разделители — обычные GS (0x1D) в данных, НЕ FNC1-кодовые слова
//     (приложение различает их: с FNC1 показывает «[FNC1]» и предупреждает о
//     структуре КМ);
//   - GS ставится только после поля переменной длины (AI 21): после AI 01
//     (14 цифр) разделитель лишний и ломает разбор в приложении ЧЗ;
//   - если сканер потерял разделители, GS достраиваются по границам полей,
//     серийный номер ЧЗ — ровно 13 знаков.
package marking

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"regexp"
	"strings"
	"unicode"

	"github.com/boombuler/barcode/datamatrix"
)

const (
	// GS — GS1-разделитель полей, как его отдаёт сканер (ASCII 0x1D).
	GS = byte(0x1d)
	// FNC1 — кодовое слово DataMatrix для GS1-заголовка символа (232).
	FNC1 = byte(232)
	// serialLen — длина серийного номера ЧЗ в AI 21.
	serialLen = 13
	// quietPx — тихая зона в модулях при отрисовке.
	quietPx = 4
	// scalePx — пикселей на модуль при отрисовке.
	scalePx = 8
)

// Field — одно поле кода маркировки: AI и значение.
type Field struct {
	AI    string
	Value string
}

// ParseResult — разбор сырой строки КМ: что пришло со сканера.
type ParseResult struct {
	AIM     string  // префикс символогии сканера (]d2 и т.п.), если был
	Fields  []Field // поля по AI
	OK      bool    // есть AI 01 и AI 21 — структурно похоже на КМ
	GSCount int     // сколько GS в строке
	Len     int     // длина строки после снятия префикса/переводов строк
	WithGS  string  // строка с достроенными GS (когда сканер их не передал)
}

// StripAIM снимает AIM-префикс символогии (]d2, ]Q3, ]C1 …) и хвостовые
// переводы строк, которые добавляют сканеры.
func StripAIM(s string) (string, string) {
	s = strings.TrimRight(s, "\r\n")
	aim := ""
	if len(s) >= 3 && s[0] == ']' {
		if (s[1] >= 'a' && s[1] <= 'z' || s[1] >= 'A' && s[1] <= 'Z') && s[2] >= '0' && s[2] <= '9' {
			aim = s[:3]
			s = s[3:]
		}
	}

	return s, aim
}

// Canonical приводит строку к каноническому виду: без AIM-префикса и без
// ведущего GS (FNC1-заголовок символа, zxing его отдаёт как GS).
func Canonical(s string) string {
	s, _ = StripAIM(s)

	return strings.TrimLeft(s, string(GS))
}

// Analyze разбирает сырую строку КМ: AI 01 (GTIN), 21 (серийник), 91/92/93
// (криптохвост). Разбор терпимый: показываем то, что реально пришло.
func Analyze(raw string) ParseResult {
	s, aim := StripAIM(raw)
	s = strings.TrimLeft(s, string(GS))
	res := ParseResult{AIM: aim, Len: len(s)}
	for i := 0; i < len(s); i++ {
		if s[i] == GS {
			res.GSCount++
		}
	}

	// Встречается в живых КМ: GS стоит внутри AI 21 — между «2» и «1»
	// («…GTIN» GS «1…серийник»). Убираем его для разбора: на данные AI это
	// не влияет, а без склейки серийник терялся.
	if len(s) >= 19 && strings.HasPrefix(s, "01") && allDigits(s[2:16]) &&
		s[16] == '2' && s[17] == GS && s[18] == '1' {
		s = s[:17] + s[18:]
	}

	parts := strings.Split(s, string(GS))
	for _, p := range parts {
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, "01") && len(p) >= 16 && allDigits(p[2:16]) {
			res.Fields = append(res.Fields, Field{AI: "01", Value: p[2:16]})
			if rest := p[16:]; rest != "" {
				res.Fields = append(res.Fields, splitTail(rest)...)
			}

			continue
		}
		res.Fields = append(res.Fields, splitTail(p)...)
	}

	has := func(ai string) bool {
		for _, f := range res.Fields {
			if f.AI == ai {
				return true
			}
		}

		return false
	}

	if !has("01") || !has("21") {
		return res
	}
	res.OK = true
	if res.GSCount == 0 {
		res.WithGS = BuildGS1(res.Fields)
	}

	return res
}

// BuildGS1 собирает строку с GS-разделителями по границам полей. GS ставится
// только после AI переменной длины (всё, кроме 01 и 93); пустая строка — если
// в полях есть нераспознанный фрагмент.
func BuildGS1(fields []Field) string {
	if len(fields) < 2 {
		return ""
	}
	var b strings.Builder
	for i, f := range fields {
		if f.AI == "?" {
			return ""
		}
		if i > 0 && fields[i-1].AI != "01" {
			b.WriteByte(GS)
		}
		b.WriteString(f.AI)
		b.WriteString(f.Value)
	}

	return b.String()
}

// splitTail разбирает остаток поля, начиная с AI 21/91/92/93: 21 — переменной
// длины (ровно 13 знаков у ЧЗ), 91 и 93 — 4 знака, 92 — до конца поля.
func splitTail(p string) []Field {
	var out []Field
	for p != "" {
		switch {
		case strings.HasPrefix(p, "21"):
			val := p[2:]
			if len(val) > serialLen {
				out = append(out, Field{AI: "21", Value: val[:serialLen]})
				p = val[serialLen:]
			} else {
				out = append(out, Field{AI: "21", Value: val})
				p = ""
			}
		case strings.HasPrefix(p, "91") && len(p) >= 6:
			out = append(out, Field{AI: "91", Value: p[2:6]})
			p = p[6:]
		case strings.HasPrefix(p, "92") && len(p) > 2:
			out = append(out, Field{AI: "92", Value: p[2:]})
			p = ""
		case strings.HasPrefix(p, "93") && len(p) >= 6:
			out = append(out, Field{AI: "93", Value: p[2:6]})
			p = p[6:]
		default:
			out = append(out, Field{AI: "?", Value: p})
			p = ""
		}
	}

	return out
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}

	return len(s) > 0
}

// GSSymbolString возвращает строку с GS-разделителями, из которой строится
// GS1 DataMatrix: если сканер разделители не передал, они достраиваются по
// границам AI (без них символ получается обычным DataMatrix и приложение ЧЗ
// его не принимает).
func GSSymbolString(raw string) (s string, gs1, rebuilt bool) {
	s = Canonical(raw)
	if strings.ContainsRune(s, rune(GS)) {
		return s, true, false
	}
	if p := Analyze(raw); p.WithGS != "" {
		return p.WithGS, true, true
	}

	return s, false, false
}

// SymbolContent готовит содержимое для энкодера DataMatrix: ведущий FNC1
// (GS1-заголовок) + строка с обычными GS-разделителями в данных.
func SymbolContent(raw string) (content string, gs1, rebuilt bool) {
	s, gs1, rebuilt := GSSymbolString(raw)
	if !gs1 {
		return s, false, false
	}

	return string([]byte{FNC1}) + s, true, rebuilt
}

// EncodePNG собирает GS1 DataMatrix из сырой строки КМ и отдаёт PNG с тихой
// зоной (белое поле), пригодный для печати и сканирования.
func EncodePNG(raw string) ([]byte, error) {
	content, _, _ := SymbolContent(raw)
	if content == "" {
		return nil, fmt.Errorf("пустая строка кода")
	}
	// boombuler понимает FNC1 (232) в байтах строки; gozxing-энкодер FNC1 не умеет.
	code, err := datamatrix.Encode(content)
	if err != nil {
		return nil, fmt.Errorf("кодирование DataMatrix: %w", err)
	}
	bounds := code.Bounds()
	modW, modH := bounds.Dx(), bounds.Dy()

	img := image.NewPaletted(
		image.Rect(0, 0, (modW+2*quietPx)*scalePx, (modH+2*quietPx)*scalePx),
		color.Palette{color.White, color.Black},
	)
	for y := 0; y < modH; y++ {
		for x := 0; x < modW; x++ {
			r, g, b, _ := code.At(x, y).RGBA()
			idx := uint8(0)
			if r+g+b < 3*0x4000 {
				idx = 1
			}
			for dy := 0; dy < scalePx; dy++ {
				for dx := 0; dx < scalePx; dx++ {
					img.SetColorIndex((x+quietPx)*scalePx+dx, (y+quietPx)*scalePx+dy, idx)
				}
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, fmt.Errorf("png: %w", err)
	}

	return buf.Bytes(), nil
}

// ruToEN — перевод символов, набранных в русской раскладке, по позициям
// клавиш Windows ЙЦУКЕН (без Shift и с Shift). Пистолет эмулирует клавиатуру,
// и при включённой русской раскладке латинские ссылки приходят кириллицей.
var ruToEN = func() map[rune]rune {
	const (
		enLo = "`1234567890-=qwertyuiop[]\\asdfghjkl;'zxcvbnm,./"
		ruLo = "ё1234567890-=йцукенгшщзхъ\\фывапролджэячсмитьбю."
		enHi = "~!@#$%^&*()_+QWERTYUIOP{}|ASDFGHJKL:\"ZXCVBNM<>?"
		ruHi = "Ё!\"№;%:?*()_+ЙЦУКЕНГШЩЗХЪ/ФЫВАПРОЛДЖЭЯЧСМИТЬБЮ,"
	)
	m := make(map[rune]rune, 94)
	put := func(ru, en string) {
		rr, ee := []rune(ru), []rune(en)
		for i, r := range rr {
			if i < len(ee) {
				m[r] = ee[i]
			}
		}
	}
	put(ruLo, enLo)
	put(ruHi, enHi)

	return m
}()

// hasCyrillic сообщает, есть ли в строке русские буквы (или «№»).
func hasCyrillic(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Cyrillic, r) || r == '№' {
			return true
		}
	}

	return false
}

// FixLayout возвращает строку, переведённую из русской раскладки обратно в
// латинскую, если в ней была кириллица. Строки без кириллицы не трогаем: ввод
// в EN-раскладке и так правильный.
func FixLayout(s string) (string, bool) {
	if !hasCyrillic(s) {
		return s, false
	}
	var b strings.Builder
	changed := false
	for _, r := range s {
		if e, ok := ruToEN[r]; ok {
			b.WriteRune(e)
			if e != r {
				changed = true
			}

			continue
		}
		b.WriteRune(r)
	}
	if !changed {
		return s, false
	}

	return b.String(), true
}

// uuidRe — uuid заказа в ссылке МойСклада или в чистом виде.
var uuidRe = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// ParseOrderID достаёт id заказа из ссылки вида
// https://mskld.ru/ent/customerorder/<uuid> (или из самого uuid).
func ParseOrderID(raw string) (string, bool) {
	m := uuidRe.FindString(strings.TrimSpace(raw))
	if m == "" {
		return "", false
	}

	return strings.ToLower(m), true
}
