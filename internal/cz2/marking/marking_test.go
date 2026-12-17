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
	if len(content) == 0 || content[0] != FNC1 {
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
