package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 真起一个回环 HTTP 服务，用真实网络请求验证路由与错误体，不 mock。
func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(NewEngine("test").Handler())
	t.Cleanup(ts.Close)
	return ts
}

func getJSON(t *testing.T, url string) (int, map[string]any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s 失败：%v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("响应不是合法 JSON：%v", err)
	}
	return resp.StatusCode, body
}

func errorField(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	e, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("响应缺少 error 对象：%#v", body)
	}
	for _, k := range []string{"code", "message", "next"} {
		s, _ := e[k].(string)
		if s == "" {
			t.Errorf("错误体缺少 %s：%#v", k, e)
		}
	}
	return e
}

func TestHealthOverRealHTTP(t *testing.T) {
	ts := newTestServer(t)
	status, body := getJSON(t, ts.URL+"/api/v1/health")
	if status != http.StatusOK {
		t.Fatalf("健康探针状态码 = %d，期望 200", status)
	}
	// 健康探针只暴露引擎自身状态，不得出现任何业务字段。
	allowed := map[string]bool{"status": true, "version": true, "last_tick": true}
	for k := range body {
		if !allowed[k] {
			t.Errorf("健康探针泄露了业务字段：%q", k)
		}
	}
	for _, k := range []string{"issues", "runs", "projects", "cost", "tickets", "leases"} {
		if _, present := body[k]; present {
			t.Errorf("健康探针不应包含 %q", k)
		}
	}
}

func TestUnknownPathReturnsUnified404(t *testing.T) {
	ts := newTestServer(t)
	status, body := getJSON(t, ts.URL+"/api/v1/does-not-exist")
	if status != http.StatusNotFound {
		t.Fatalf("未知路径状态码 = %d，期望 404", status)
	}
	if e := errorField(t, body); e["code"] != "not_found" {
		t.Errorf("错误码 = %v，期望 not_found", e["code"])
	}
}

func TestWrongMethodReturnsUnified405(t *testing.T) {
	ts := newTestServer(t)
	resp, err := http.Post(ts.URL+"/api/v1/health", "application/json", nil)
	if err != nil {
		t.Fatalf("POST 失败：%v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("错误方法状态码 = %d，期望 405", resp.StatusCode)
	}
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if e := errorField(t, body); e["code"] != "method_not_allowed" {
		t.Errorf("错误码 = %v，期望 method_not_allowed", e["code"])
	}
}

func TestBadQueryReturnsUnified400(t *testing.T) {
	ts := newTestServer(t)
	status, body := getJSON(t, ts.URL+"/api/v1/health?bogus=1")
	if status != http.StatusBadRequest {
		t.Fatalf("带非法参数状态码 = %d，期望 400", status)
	}
	if e := errorField(t, body); e["code"] != "bad_request" {
		t.Errorf("错误码 = %v，期望 bad_request", e["code"])
	}
}

// 处理器 panic 时中间件兜底成 500 统一错误体，而不是断连或纯文本；请求 ID 可 grep。
func TestPanicReturnsUnified500WithRequestID(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/boom", func(http.ResponseWriter, *http.Request) {
		panic("炸了")
	})
	ts := httptest.NewServer(withMiddleware(mux))
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/boom")
	if err != nil {
		t.Fatalf("请求失败：%v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("panic 应兜底 500，得到 %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Request-ID") == "" {
		t.Error("响应应带 X-Request-ID 供日志检索")
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("panic 响应应是合法 JSON：%v", err)
	}
	if e := errorField(t, body); e["code"] != "internal_error" {
		t.Errorf("错误码 = %v，期望 internal_error", e["code"])
	}
	if strings.Contains(body["error"].(map[string]any)["message"].(string), "炸了") {
		t.Error("内部 panic 细节不应泄露给调用方")
	}
}

// 调用方给的 X-Request-ID 原样回传，便于跨系统串日志。
func TestRequestIDIsEchoed(t *testing.T) {
	ts := newTestServer(t)
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Request-ID", "trace-126")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if got := resp.Header.Get("X-Request-ID"); got != "trace-126" {
		t.Errorf("X-Request-ID = %q，期望原样回传 trace-126", got)
	}
}

// 七类状态码经真实网络逐个验证（用生产 WriteError 挂测试路由，验证类别→状态码映射本身）。
func TestErrorCategoriesOverRealHTTP(t *testing.T) {
	mux := http.NewServeMux()
	register := func(path string, cat Category, code string) {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			WriteError(w, NewAPIError(cat, code, "中文说明：错在哪", "下一步：照做这个"))
		})
	}
	register("/t/400", CatBadRequest, "bad_request")
	register("/t/404", CatNotFound, "not_found")
	register("/t/409", CatConflict, "conflict")
	register("/t/422", CatUnprocessable, "unprocessable")
	register("/t/429", CatTooManyRequests, "too_many_requests")
	register("/t/503", CatUnavailable, "engine_unavailable")
	register("/t/500", CatInternal, "internal_error")
	ts := httptest.NewServer(mux)
	defer ts.Close()

	cases := map[string]int{
		"/t/400": http.StatusBadRequest,
		"/t/404": http.StatusNotFound,
		"/t/409": http.StatusConflict,
		"/t/422": http.StatusUnprocessableEntity,
		"/t/429": http.StatusTooManyRequests,
		"/t/503": http.StatusServiceUnavailable,
		"/t/500": http.StatusInternalServerError,
	}
	for path, want := range cases {
		status, body := getJSON(t, ts.URL+path)
		if status != want {
			t.Errorf("%s 状态码 = %d，期望 %d", path, status, want)
		}
		errorField(t, body)
	}
}
