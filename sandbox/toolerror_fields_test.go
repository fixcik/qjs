package sandbox_test

import (
	"context"
	"encoding/json"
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
		},
	}, `try { tools.x() } catch (e) { [
		JSON.stringify(e), e.name, e.stack === "fake stack", e.constructor === Error,
		Object.getPrototypeOf(e) === Error.prototype, Object.getOwnPropertyNames(e).includes("__proto__"),
	] }`)
	want := `["{\"message\":\"real message\",\"code\":\"real_code\",\"a\":\"1\",\"b\":\"2\"}","Error",false,true,true,false]`
	if got != want {
		t.Fatalf("reserved field keys:\n got %s\nwant %s", got, want)
	}
}

func TestToolErrorFieldIsTrimmedToUTF8Boundary(t *testing.T) {
	big := strings.Repeat("ж", 50<<10) // 100 КиБ кириллицы
	got := runToolError(t, &sandbox.ToolError{Code: "big", Message: "m", Fields: map[string]string{"user_text": big}},
		`try { tools.x() } catch (e) { [e.user_text.length, e.user_text.endsWith("ж")] }`)
	if got != `[8192,true]` {
		t.Fatalf("field value is not clipped to 16 KiB on a rune boundary: %s", got)
	}
}
