package sandbox_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/fixcik/qjs/sandbox"
)

// toolErrorHost отвечает на любой вызов тула переданной ошибкой.
func toolErrorHost(te *sandbox.ToolError) sandbox.Host {
	return sandbox.HostFunc(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return nil, te
	})
}

func runToolError(t *testing.T, te *sandbox.ToolError, src string) string {
	t.Helper()
	res := mustOK(t, sandbox.Request{
		Source: src,
		Tools:  []string{"x"},
		Host:   toolErrorHost(te),
		Limits: sandbox.Limits{Memory: 4 << 20},
	})
	return string(res.Value)
}

func TestToolErrorCarriesFields(t *testing.T) {
	got := runToolError(t, &sandbox.ToolError{
		Code:    "confirm_declined",
		Message: "declined",
		Fields:  map[string]string{"user_text": "wrong project"},
	}, `try { tools.x() } catch (e) { [e.user_text, JSON.stringify(e), e instanceof Error, e.name] }`)
	want := `["wrong project","{\"message\":\"declined\",\"code\":\"confirm_declined\",\"user_text\":\"wrong project\"}",true,"Error"]`
	if got != want {
		t.Fatalf("tool error with fields:\n got %s\nwant %s", got, want)
	}
}

func TestToolErrorWithoutFieldsHasOnlyMessageAndCode(t *testing.T) {
	got := runToolError(t, &sandbox.ToolError{Code: "busy", Message: "try later"},
		`try { tools.x() } catch (e) { [JSON.stringify(e), "user_text" in e, Object.keys(e)] }`)
	want := `["{\"message\":\"try later\",\"code\":\"busy\"}",false,["message","code"]]`
	if got != want {
		t.Fatalf("tool error without fields:\n got %s\nwant %s", got, want)
	}
}

func TestToolErrorSkipsReservedFieldKeys(t *testing.T) {
	got := runToolError(t, &sandbox.ToolError{
		Code:    "real_code",
		Message: "real message",
		Fields: map[string]string{
			"message": "fake message", "code": "fake_code", "name": "FakeError", "stack": "fake stack",
			"__proto__": "fake proto", "constructor": "fake ctor", "b": "2", "a": "1",
			// Префиксы и продолжения зарезервированных ключей — обычные поля.
			"cod": "3", "n": "4", "messages": "5",
		},
	}, `try { tools.x() } catch (e) { [
		JSON.stringify(e), e.name, e.stack === "fake stack", e.constructor === Error,
		Object.getPrototypeOf(e) === Error.prototype, Object.getOwnPropertyNames(e).includes("__proto__"),
	] }`)
	want := `["{\"message\":\"real message\",\"code\":\"real_code\",\"a\":\"1\",\"b\":\"2\",\"cod\":\"3\",\"messages\":\"5\",\"n\":\"4\"}","Error",false,true,true,false]`
	if got != want {
		t.Fatalf("reserved field keys:\n got %s\nwant %s", got, want)
	}
}

func TestToolErrorFieldIsTrimmedToUTF8Boundary(t *testing.T) {
	// Однобайтовый префикс сдвигает границу 16 КиБ на середину «ж».
	big := "a" + strings.Repeat("ж", 50<<10) // 100 КиБ кириллицы
	got := runToolError(t, &sandbox.ToolError{Code: "big", Message: "m", Fields: map[string]string{"user_text": big}},
		`try { tools.x() } catch (e) { [e.user_text.length, e.user_text.endsWith("ж")] }`)
	if got != `[8192,true]` {
		t.Fatalf("field value is not clipped to 16 KiB on a rune boundary: %s", got)
	}
}

func TestToolErrorSkipsPrototypeKeys(t *testing.T) {
	got := runToolError(t, &sandbox.ToolError{
		Code:    "c",
		Message: "m",
		Fields: map[string]string{
			"toString": "x", "valueOf": "x", "toLocaleString": "x", "hasOwnProperty": "x", "isPrototypeOf": "x",
			"ok": "1",
		},
	}, `try { tools.x() } catch (e) { [String(e), `+"`${e}`"+`, e.hasOwnProperty("ok"), JSON.stringify(e)] }`)
	want := `["Error: m","Error: m",true,"{\"message\":\"m\",\"code\":\"c\",\"ok\":\"1\"}"]`
	if got != want {
		t.Fatalf("prototype keys:\n got %s\nwant %s", got, want)
	}
}

func TestToolErrorAcceptsOnlyIdentifierKeys(t *testing.T) {
	got := runToolError(t, &sandbox.ToolError{
		Code:    "c",
		Message: "m",
		Fields: map[string]string{
			"10": "x", "9": "x", "1": "x", "": "x", "1a": "x", "a-b": "x", "a b": "x", "ключ": "x",
			"z": "3", "_x": "2", "B": "1",
		},
	}, `try { tools.x() } catch (e) { JSON.stringify(e) }`)
	want := `"{\"message\":\"m\",\"code\":\"c\",\"B\":\"1\",\"_x\":\"2\",\"z\":\"3\"}"`
	if got != want {
		t.Fatalf("identifier keys in byte order:\n got %s\nwant %s", got, want)
	}
}

func TestToolErrorSkipsLongKey(t *testing.T) {
	got := runToolError(t, &sandbox.ToolError{
		Code:    "c",
		Message: "m",
		Fields: map[string]string{
			strings.Repeat("k", 10<<20): "v", strings.Repeat("a", 65): "v", strings.Repeat("b", 64): "v",
		},
	}, `try { tools.x() } catch (e) { Object.keys(e).map(k => k.length) }`)
	if got != `[7,4,64]` {
		t.Fatalf("keys longer than 64 bytes must be skipped, not clipped: %s", got)
	}
}

func TestToolErrorKeepsAtMost16Fields(t *testing.T) {
	fields := make(map[string]string, 9100)
	for i := range 9100 {
		fields[fmt.Sprintf("f%04d", i)] = strings.Repeat("v", 1000)
	}
	got := runToolError(t, &sandbox.ToolError{Code: "c", Message: "m", Fields: fields},
		`try { tools.x() } catch (e) { const k = Object.keys(e); [k.length, k[2], k[k.length - 1]] }`)
	if got != `[18,"f0000","f0015"]` {
		t.Fatalf("want message, code and the first 16 fields in key order: %s", got)
	}
}

func TestToolErrorSkipsFieldsOverBudget(t *testing.T) {
	fields := map[string]string{"z": "small"}
	for i := range 12 {
		fields[fmt.Sprintf("f%02d", i)] = strings.Repeat("v", 3000)
	}
	got := runToolError(t, &sandbox.ToolError{Code: "c", Message: "m", Fields: fields},
		`try { tools.x() } catch (e) { const k = Object.keys(e); [k.length, k[k.length - 2], k[k.length - 1]] }`)
	// Бюджет 32 КиБ на ключи и значения: влезают f00…f09 (10 × 3003 байт),
	// f10 и f11 пропускаются, а меньшее z за ними ещё влезает.
	if got != `[13,"f09","z"]` {
		t.Fatalf("fields over the 32 KiB budget must be skipped in key order: %s", got)
	}
}

func TestToolErrorBudgetBoundaryIsExact(t *testing.T) {
	src := `try { tools.x() } catch (e) { Object.keys(e).slice(2) }`
	// Ключ 1 байт + значение 16383 байт: два поля ровно в 32768 байт бюджета,
	// пустому c с ключом в 1 байт места уже нет.
	got := runToolError(t, &sandbox.ToolError{Code: "c", Message: "m", Fields: map[string]string{
		"a": strings.Repeat("v", 16383), "b": strings.Repeat("v", 16383), "c": "",
	}}, src)
	if got != `["a","b"]` {
		t.Fatalf("fields filling the budget exactly must fit and leave no room: %s", got)
	}
	// a длиннее на байт: b не влезает, c ещё влезает.
	got = runToolError(t, &sandbox.ToolError{Code: "c", Message: "m", Fields: map[string]string{
		"a": strings.Repeat("v", 16384), "b": strings.Repeat("v", 16383), "c": "",
	}}, src)
	if got != `["a","c"]` {
		t.Fatalf("one byte over the budget must skip b: %s", got)
	}
}

func TestToolErrorNonIdentifierKeysDoNotUseTheLimit(t *testing.T) {
	fields := map[string]string{"user_text": "wrong project"}
	for i := range 16 {
		fields[fmt.Sprint(i)] = "x"
	}
	got := runToolError(t, &sandbox.ToolError{Code: "c", Message: "m", Fields: fields},
		`try { tools.x() } catch (e) { Object.keys(e).slice(2) }`)
	if got != `["user_text"]` {
		t.Fatalf("index-like keys must not push user_text out of the 16-field limit: %s", got)
	}
}
