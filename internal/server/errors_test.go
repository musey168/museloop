package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 五类错误各自落到对应状态码，且错误体三部分齐全。
func TestWriteErrorCategoryMapsStatusAndBody(t *testing.T) {
	cases := []struct {
		name       string
		cat        Category
		wantStatus int
	}{
		{"参数错", CatBadRequest, http.StatusBadRequest},
		{"不存在", CatNotFound, http.StatusNotFound},
		{"状态冲突", CatConflict, http.StatusConflict},
		{"校验错", CatUnprocessable, http.StatusUnprocessableEntity},
		{"触发刹车", CatTooManyRequests, http.StatusTooManyRequests},
		{"引擎不可用", CatUnavailable, http.StatusServiceUnavailable},
		{"内部错", CatInternal, http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			WriteError(rec, NewAPIError(tc.cat, "some_code", "中文说明：错在哪", "下一步：照做这个"))

			if rec.Code != tc.wantStatus {
				t.Fatalf("%s 状态码 = %d，期望 %d", tc.name, rec.Code, tc.wantStatus)
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("Content-Type = %q，期望 application/json", ct)
			}
			var body errorResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("错误体不是合法 JSON：%v（原文 %q）", err, rec.Body.String())
			}
			if body.Error.Code != "some_code" {
				t.Errorf("错误码 = %q，期望 some_code", body.Error.Code)
			}
			if body.Error.Message == "" || body.Error.Next == "" {
				t.Errorf("错误体缺少说明或下一步：%+v", body.Error)
			}
		})
	}
}

// 非 *APIError 一律按内部错，不把内部细节写进响应。
func TestWriteErrorHidesNonAPIError(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, errors.New("sql: connection reset by peer"))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d，期望 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "connection reset") {
		t.Errorf("内部细节泄露进响应：%s", rec.Body.String())
	}
	var body errorResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.Error.Code != "internal_error" || body.Error.Next == "" {
		t.Errorf("内部错响应不合规：%+v", body.Error)
	}
}
