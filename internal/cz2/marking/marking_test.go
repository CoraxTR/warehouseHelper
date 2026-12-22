package marking

import (
	"bytes"
	"image/png"
	"strings"
	"testing"
)

// Живой КМ из стенда (скан #4, 16.12.2026): 01 + 21 + 93, без GS — пистолет
// разделителей не передал.
const shortCode = "0100810020931860215U6gY2?N-mQUA93CMa0"

func TestAnalyzeShortCode(t *testing.T) {
	res := Analyze(shortCode)
	if !res.OK {
		t.Fatalf("Analyze: не разобран, поля: %+v", res.Fields)
	}
	want := []Field{
		{AI: "01", Value: "00810020931860"},
		{AI: "21", Value: "5U6gY2?N-mQUA"},
		{AI: "93", Value: "CMa0"},
	}
	if len(res.Fields) != len(want) {
		t.Fatalf("полей %d, ждали %d: %+v", len(res.Fields), len(want), res.Fields)
	}
	for i := range want {
		if res.Fields[i] != want[i] {
			t.Fatalf("поле %d: %+v, ждали %+v", i, res.Fields[i], want[i])
		}
	}
	wantGS := "0100810020931860215U6gY2?N-mQUA" + string(GS) + "93CMa0"
	if res.WithGS != wantGS {
		t.Fatalf("WithGS = %q, ждали %q", res.WithGS, wantGS)
	}
}

func TestSymbolContentGS1(t *testing.T) {
	content, gs1, rebuilt := SymbolContent(shortCode)
	if !gs1 || !rebuilt {
		t.Fatalf("gs1=%v rebuilt=%v, ждали true/true (GS достроены по AI)", gs1, rebuilt)
	}
	if content == "" || content[0] != FNC1 {
		t.Fatalf("символ должен начинаться с ведущего FNC1 (232), начало: % X", content[:min(3, len(content))])
	}
	// Внутренний разделитель — обычный GS в данных, а не FNC1: иначе приложение
	// ЧЗ показывает «[FNC1]» и предупреждает о структуре КМ.
	fnc := string([]byte{FNC1})
	if n := strings.Count(content, fnc); n != 1 {
		t.Fatalf("FNC1 в содержимом %d раз, ждали 1 (только ведущий)", n)
	}
	if !strings.Contains(content, string(GS)) {
		t.Fatal("нет GS-разделителя перед 93")
	}
	if strings.Contains(content, fnc+"93") {
		t.Fatal("перед 93 стоит FNC1 — ЧЗ так не принимает")
	}
}

func TestGSSymbolStringKeepsScannerGS(t *testing.T) {
	withGS := "0100810020931860215U6gY2?N-mQUA" + string(GS) + "93CMa0"
	s, gs1, rebuilt := GSSymbolString(string(GS) + withGS)
	if !gs1 || rebuilt {
		t.Fatalf("gs1=%v rebuilt=%v, ждали true/false (GS уже пришли)", gs1, rebuilt)
	}
	if s != withGS {
		t.Fatalf("строка %q, ждали %q", s, withGS)
	}
}

func TestEncodePNG(t *testing.T) {
	data, err := EncodePNG(shortCode)
	if err != nil {
		t.Fatalf("EncodePNG: %v", err)
	}
	if !bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		t.Fatal("результат не PNG")
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	// 22×22 модулей + тихая зона 4 с каждой стороны, 8 px на модуль.
	if b := img.Bounds(); b.Dx() != (22+2*quietPx)*scalePx || b.Dy() != b.Dx() {
		t.Fatalf("размер PNG %dx%d, ждали %d×%d", b.Dx(), b.Dy(), (22+2*quietPx)*scalePx, (22+2*quietPx)*scalePx)
	}
}

func TestFixLayout(t *testing.T) {
	// Скан #3: та же ссылка/код, набранные в русской раскладке.
	ru := "0100810020931860215Г6пН2,Т-ьЙГФ93СЬф0"
	got, changed := FixLayout(ru)
	if !changed || got != "0100810020931860215U6gY2?N-mQUA93CMa0" {
		t.Fatalf("FixLayout(%q) = %q, changed=%v", ru, got, changed)
	}
	// Строка без кириллицы не меняется.
	same, changed := FixLayout(shortCode)
	if changed || same != shortCode {
		t.Fatalf("чистую строку тронули: %q changed=%v", same, changed)
	}
	// Латинская ссылка не меняется.
	link := "https://mskld.ru/ent/customerorder/09a4d492-f9f2-11f1-0a80-1ce5000ad28a"
	if got, _ := FixLayout(link); got != link {
		t.Fatalf("латинская ссылка изменилась: %q", got)
	}
}

func TestParseOrderID(t *testing.T) {
	const id = "09a4d492-f9f2-11f1-0a80-1ce5000ad28a"
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"https://mskld.ru/ent/customerorder/" + id, id, true},
		{id, id, true},
		{"  https://online.moysklad.ru/app/#customerorder/edit?id=" + id + "&x=1", id, true},
		{strings.ToUpper(id), id, true},
		{"https://mskld.ru/ent/customerorder/", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		got, ok := ParseOrderID(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("ParseOrderID(%q) = %q, %v; ждали %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

// Икринный КМ (живой, касса 17.12.2026): серийник 6 знаков, хвост 91+92;
// GS сканер не передал — достраиваем оба разделителя.
func TestKaviarShortSerial(t *testing.T) {
	const raw = "0104620018540563215KiSsk91EE1292sUFgmeNXEW7Ti7JoRh8CawWVK5lo96yV6HvYYxZjJyg="
	r := Analyze(raw)
	if !r.OK {
		t.Fatalf("OK=false, поля: %+v", r.Fields)
	}
	wantAI := []string{"01", "21", "91", "92"}
	if len(r.Fields) != len(wantAI) {
		t.Fatalf("полей %d, ждали %d: %+v", len(r.Fields), len(wantAI), r.Fields)
	}
	for i, ai := range wantAI {
		if r.Fields[i].AI != ai {
			t.Fatalf("поле %d: AI %q, ждали %q (%+v)", i, r.Fields[i].AI, ai, r.Fields)
		}
	}
	if r.Fields[1].Value != "5KiSsk" {
		t.Fatalf("серийник %q, ждали 5KiSsk", r.Fields[1].Value)
	}
	want := "0104620018540563215KiSsk" + string(GS) + "91EE12" + string(GS) +
		"92sUFgmeNXEW7Ti7JoRh8CawWVK5lo96yV6HvYYxZjJyg="
	content, gs1, rebuilt := SymbolContent(raw)
	if !gs1 || !rebuilt {
		t.Fatalf("gs1=%v rebuilt=%v, ждали true/true", gs1, rebuilt)
	}
	if content != string([]byte{FNC1})+want {
		t.Fatalf("символ %q, ждали FNC1+%q", content, want)
	}
}

// '@' и '^' вне набора GS1: касса МойСклад отвечает на них «Недопустимые
// символы» — такой код не принимаем.
func TestBadCharsRejected(t *testing.T) {
	r := Analyze("0100810020931822215Di4m@R^h'gpH\x1d93JKTS")
	if r.OK {
		t.Fatal("OK=true, ждали false: в коде недопустимые символы")
	}
	if r.BadChars != "@^" {
		t.Fatalf("BadChars=%q, ждали %q", r.BadChars, "@^")
	}
}

// Раскладка: буквы переводятся, а символы вне набора GS1 не создаются
// ('"' и ':' остаются собой, а не превращаются в '@' и '^').
func TestFixLayoutKeepsCodePunctuation(t *testing.T) {
	in := "01Г0810020931822215Di4m\"R:h'gpH"
	out, changed := FixLayout(in)
	want := "01U0810020931822215Di4m\"R:h'gpH"
	if !changed || out != want {
		t.Fatalf("FixLayout(%q) = %q (%v), ждали %q", in, out, changed, want)
	}
}

// CIS — код для МойСклада: 01+GTIN+21+серийник (без хвоста 91/92/93).
func TestCIS(t *testing.T) {
	tests := []struct {
		raw  string
		want string
	}{
		{"0104620018540563215KiSsk91EE1292sUFgmeNXEW7Ti7JoRh8CawWVK5lo96yV6HvYYxZjJyg=", "0104620018540563215KiSsk"},
		{"0100810020931822215U6gY2?N-mQUA93CMa0", "0100810020931822215U6gY2?N-mQUA"},
		{"]d20100810020931822215U6gY2?N-mQUA\x1d93CMa0", "0100810020931822215U6gY2?N-mQUA"},
		{"мусор", ""},
	}
	for _, tt := range tests {
		if got := CIS(tt.raw); got != tt.want {
			t.Errorf("CIS(%q) = %q, want %q", tt.raw, got, tt.want)
		}
	}
}

// Скан 22.12.2026: пистолет отдаёт знаки по русской таблице — кириллица в
// буквах, а «:» и «?» как есть. Раньше «?» в конце уходил в «&» (перевод по
// позициям клавиш применялся и к ASCII), и КМ переставал совпадать с этикеткой.
func TestFixLayoutKeepsASCIIWhenKeyboardTableIsRussian(t *testing.T) {
	in := "0104660307800121215:йШФЩЙППЭРи?"
	want := "0104660307800121215:qIAOQGG\"Hb?"
	out, changed := FixLayout(in)
	if !changed || out != want {
		t.Fatalf("FixLayout(%q) = %q (%v), ждали %q", in, out, changed, want)
	}

	// Точка при таких знаках тоже остаётся точкой, а не «/».
	out, _ = FixLayout("01Ж6:п.и?")
	if out != "01:6:g.b?" {
		t.Fatalf("FixLayout с точкой = %q, ждали %q", out, "01:6:g.b?")
	}
}

// КМ с «&» и «<» в серийнике (живой пример 22.12.2026): оба знака допустимы
// GS1, и оба раскладки касаются по-разному — «&» в US-раскладке под RU даёт
// «?», а «<» — «Б». Проверяем, что обратный перевод возвращает исходник в обоих
// режимах пистолета (US-раскладка под RU и пистолет с русской таблицей).
func TestFixLayoutKeepsAmpersandAndAngle(t *testing.T) {
	const want = "01046603078001212159XZcs4&r<hc8"
	tests := []struct {
		name string
		in   string
	}{
		// Пистолет в US-раскладке, ОС в RU: «&» → «?», «<» → «Б».
		{"us-pod-ru", "01046603078001212159ЧЯсы4?кБрс8"},
		// Пистолет с русской таблицей: знаки пришли собой, кириллица — в буквах.
		{"russkaya-tablica", "01046603078001212159ЧЯсы4&к<рс8"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, changed := FixLayout(tc.in)
			if !changed || out != want {
				t.Fatalf("FixLayout(%q) = %q (%v), ждали %q", tc.in, out, changed, want)
			}
		})
	}
	// А сам КМ без кириллицы не трогаем вовсе.
	if out, changed := FixLayout(want); changed || out != want {
		t.Fatalf("чистый КМ изменился: %q (%v)", out, changed)
	}
}
