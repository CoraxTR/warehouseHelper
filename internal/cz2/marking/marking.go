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
	"errors"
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
	// serialLen — длина серийного номера ЧЗ в AI 21 (стандарт ЧЗ).
	serialLen = 13
	// quietPx — тихая зона в модулях при отрисовке.
	quietPx = 4
	// scalePx — пикселей на модуль при отрисовке.
	scalePx = 8
)

// serialLens — длины серийника (AI 21), которые встречаются в живых КМ:
// 13 — стандарт ЧЗ, 6 — икра (01…21 5KiSsk 91EE12 92…, проверено на кассе
// 17.12.2026). При разборе берём ту, при которой хвост 91/92/93 разбирается
// целиком.
var serialLens = []int{serialLen, 6}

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
	// BadChars — символы вне набора GS1 (CSET 82): касса МойСклад на них
	// отвечает «Недопустимые символы».
	BadChars string
}

// StripAIM снимает AIM-префикс символогии (]d2, ]Q3, ]C1 …) и хвостовые
// переводы строк, которые добавляют сканеры.
func StripAIM(s string) (data, aim string) {
	s = strings.TrimRight(s, "\r\n")
	aim = ""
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
	res := ParseResult{AIM: aim, Len: len(s), GSCount: strings.Count(s, string(GS))}

	// Встречается в живых КМ: GS стоит внутри AI 21 — между «2» и «1»
	// («…GTIN» GS «1…серийник»). Убираем его для разбора: на данные AI это
	// не влияет, а без склейки серийник терялся.
	if len(s) >= 19 && strings.HasPrefix(s, "01") && allDigits(s[2:16]) &&
		s[16] == '2' && s[17] == GS && s[18] == '1' {
		s = s[:17] + s[18:]
	}

	res.Fields = splitFields(s)

	if bad := badChars(s); bad != "" {
		res.BadChars = bad

		return res
	}
	if !hasAI(res.Fields, "01") || !hasAI(res.Fields, "21") || hasAI(res.Fields, "?") {
		return res
	}
	res.OK = true
	if res.GSCount == 0 {
		res.WithGS = BuildGS1(res.Fields)
	}

	return res
}

// splitFields — поля КМ по AI: поле с 01 (16 знаков) + разбор остатка.
func splitFields(s string) []Field {
	var fields []Field
	for p := range strings.SplitSeq(s, string(GS)) {
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, "01") && len(p) >= 16 && allDigits(p[2:16]) {
			fields = append(fields, Field{AI: "01", Value: p[2:16]})
			if rest := p[16:]; rest != "" {
				fields = append(fields, splitTail(rest)...)
			}

			continue
		}
		fields = append(fields, splitTail(p)...)
	}

	return fields
}

// hasAI — есть ли среди полей поле с этим AI.
func hasAI(fields []Field, ai string) bool {
	for _, f := range fields {
		if f.AI == ai {
			return true
		}
	}

	return false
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

// parseCrypto разбирает криптохвост (91/92/93): 91 и 93 — 4 знака, 92 — до
// конца; нераспознанный кусок — поле с AI «?».
func parseCrypto(p string) []Field {
	var out []Field
	for p != "" {
		switch {
		case strings.HasPrefix(p, "91") && len(p) >= 6:
			out = append(out, Field{AI: "91", Value: p[2:6]})
			p = p[6:]
		case strings.HasPrefix(p, "93") && len(p) >= 6:
			out = append(out, Field{AI: "93", Value: p[2:6]})
			p = p[6:]
		case strings.HasPrefix(p, "92") && len(p) > 2:
			out = append(out, Field{AI: "92", Value: p[2:]})
			p = ""
		default:
			out = append(out, Field{AI: "?", Value: p})
			p = ""
		}
	}

	return out
}

// splitTail разбирает остаток поля после 01: AI 21 (серийник переменной
// длины, см. serialLens), дальше хвост 91/92/93.
func splitTail(p string) []Field {
	if !strings.HasPrefix(p, "21") {
		return parseCrypto(p)
	}
	val := p[2:]
	for _, l := range serialLens {
		if len(val) <= l {
			continue
		}
		tail := parseCrypto(val[l:])
		clean := true
		for _, f := range tail {
			if f.AI == "?" {
				clean = false

				break
			}
		}
		if clean {
			return append([]Field{{AI: "21", Value: val[:l]}}, tail...)
		}
	}
	if len(val) > serialLen {
		return append([]Field{{AI: "21", Value: val[:serialLen]}}, parseCrypto(val[serialLen:])...)
	}

	return []Field{{AI: "21", Value: val}}
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}

	return s != ""
}

// badChars — знаки строки вне набора GS1 (CSET 82), по одному разу.
func badChars(s string) string {
	var bad []byte
	seen := map[byte]bool{}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == GS || seen[c] || gs1Allowed(c) {
			continue
		}
		seen[c] = true
		bad = append(bad, c)
	}

	return string(bad)
}

// gs1Allowed — знак входит в набор GS1 (CSET 82): цифры, латиница и знаки
// !" % & ' ( ) * + , - . / : ; < = > ? _ ; вне набора — # $ @ [ \ ] ^ ` { | } ~
// и пробел.
func gs1Allowed(c byte) bool {
	if c <= 0x20 || c > 0x7e {
		return false
	}
	switch c {
	case '#', '$', '@', '[', '\\', ']', '^', '`', '{', '|', '}', '~':
		return false
	}

	return true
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
		return nil, errors.New("пустая строка кода")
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
	for y := range modH {
		for x := range modW {
			r, g, b, _ := code.At(x, y).RGBA()
			idx := uint8(0)
			if r+g+b < 3*0x4000 {
				idx = 1
			}
			for dy := range scalePx {
				for dx := range scalePx {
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
			// Цели вне набора GS1 не берём: в КМ знаки «@ ^ $ # { } | ~»
			// запрещены (касса их отвергает), а на русской клавиатуре те же
			// клавиши дают допустимые «: " ; № Х Ъ /».
			if i < len(ee) && ee[i] < 0x7f && gs1Allowed(byte(ee[i])) {
				m[r] = ee[i]
			}
		}
	}
	put(ruLo, enLo)
	put(ruHi, enHi)

	return m
}()

// asciiKept — знаки ASCII, которые при русской раскладке пришли бы ДРУГИМИ
// символами (их клавиши в ЙЦУКЕН дают кириллицу или знак вне GS1): «:» ← Ж,
// «;» ← ж, «"» ← Э, «?» ← &, «,» ← ?, «.» ← ю/ю... Значит, если в строке с
// кириллицей такие знаки всё же есть ASCII-как-есть, раскладка тут ни при чём:
// пистолет шлёт знаки по русской таблице, и ASCII переводить нельзя — иначе
// «?» превращается в «&» (живой скан 22.12.2026:
// 0104660307800121215:qIAOQGG"Hb? → …Hb&), а «.» в «/».
const asciiKept = `"&'/:;<>`

// asciiIntact — знаки ASCII в строке верные (пистолет с русской таблицей):
// в строке с кириллицей есть хоть один знак из asciiKept.
func asciiIntact(s string) bool {
	return strings.ContainsAny(s, asciiKept)
}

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
//
// Знаки ASCII переводим только когда раскладка «съела» и их (в строке нет ни
// одного знака из asciiKept): иначе «?» уходит в «&» — пистолет с русской
// таблицей отдаёт «?» и «:» как есть, и перевод по позициям клавиш портит КМ.
func FixLayout(s string) (string, bool) {
	if !hasCyrillic(s) {
		return s, false
	}
	keepASCII := asciiIntact(s)
	var b strings.Builder
	changed := false
	for _, r := range s {
		if keepASCII && r < 0x7f {
			b.WriteRune(r)

			continue
		}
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

// CIS возвращает код маркировки в «коротком» виде для МойСклада:
// 01+GTIN+21+серийник, без хвоста 91/92/93. Именно такой формат МС принимает
// в trackingCodes[].cis (37-значный с 93 → 412 «неверный формат кода
// маркировки»). Пустая строка — если полей 01/21 нет.
func CIS(raw string) string {
	p := Analyze(raw)
	var gtin, serial string
	for _, f := range p.Fields {
		switch f.AI {
		case "01":
			gtin = f.Value
		case "21":
			serial = f.Value
		default:
			// хвост 91/92/93 для cis не нужен
		}
	}
	if gtin == "" || serial == "" {
		return ""
	}

	return "01" + gtin + "21" + serial
}
