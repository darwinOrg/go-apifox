package apifox

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/darwinOrg/go-web/wrapper"
)

// userQuery 与 resultResp 是 SyncRequestApisToApifox 的占位请求/响应对象，
// 仅用于验证「RequestApi → OpenAPI → Apifox 导入」链路，内部结构不影响断言。
type userQuery struct {
	Name string `form:"user_name" json:"userName" remark:"用户名"`
}

type resultResp struct {
	Code int `json:"code" remark:"状态码"`
}

type recordedRequest struct {
	Method      string
	Path        string
	RawQuery    string
	Header      http.Header
	Body        []byte
	ContentType string
}

type requestRecorder struct {
	mu       sync.Mutex
	requests []recordedRequest
}

func (r *requestRecorder) record(req *http.Request) []byte {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.requests = append(r.requests, recordedRequest{
		Method:      req.Method,
		Path:        req.URL.Path,
		RawQuery:    req.URL.RawQuery,
		Header:      req.Header.Clone(),
		Body:        append([]byte(nil), body...),
		ContentType: req.Header.Get("Content-Type"),
	})
	r.mu.Unlock()
	return body
}

func (r *requestRecorder) all() []recordedRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedRequest(nil), r.requests...)
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func successResult(data any) map[string]any {
	return map[string]any{"success": true, "data": data}
}

func failedResult(message string) map[string]any {
	return map[string]any{"success": false, "message": message}
}

func TestSyncSwaggerJsonBytesToApifoxFolderMatchAndImport(t *testing.T) {
	recorder := &requestRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.record(r)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/p1/api-detail-folders":
			writeJSON(w, successResult([]map[string]any{
				{"id": 1, "name": "测试1", "parentId": "0"},
				{"id": 2, "name": "测试2", "parentId": "0"},
				{"id": 3, "name": "测试2", "parentId": "1"},
			}))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/p1/import-data":
			writeJSON(w, successResult(map[string]any{"id": 100}))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	swaggerBytes := []byte(`{"swagger":"2.0","info":{"title":"t"},"paths":{}}`)
	req := &SyncToApifoxRequest{
		ProjectId:     "p1",
		AccessToken:   "token",
		ApiFolderPath: "/测试1//测试2/",
		BaseUrl:       server.URL + "/",
	}

	if err := SyncSwaggerJsonBytesToApifox(req, swaggerBytes); err != nil {
		t.Fatalf("同步失败: %v", err)
	}
	if req.ApiOverwriteMode != "" || req.SchemaOverwriteMode != "" {
		t.Fatalf("同步不应修改调用方入参: %+v", req)
	}

	requests := recorder.all()
	if len(requests) != 2 {
		t.Fatalf("请求数量错误，期望 2，实际 %d: %+v", len(requests), requests)
	}

	detailReq := requests[0]
	if detailReq.Method != http.MethodGet || detailReq.Path != "/api/v1/projects/p1/api-detail-folders" {
		t.Fatalf("获取目录请求错误: %+v", detailReq)
	}
	if detailReq.RawQuery != "locale=zh-CN" {
		t.Fatalf("获取目录 query 错误: %s", detailReq.RawQuery)
	}
	if detailReq.Header.Get("Authorization") != "Bearer token" || detailReq.Header.Get("X-Apifox-Version") != "2024-01-20" {
		t.Fatalf("获取目录 headers 错误: %+v", detailReq.Header)
	}

	importReq := requests[1]
	if importReq.Method != http.MethodPost || importReq.Path != "/api/v1/projects/p1/import-data" {
		t.Fatalf("导入请求错误: %+v", importReq)
	}
	if importReq.RawQuery != "locale=zh-CN" {
		t.Fatalf("导入 query 错误: %s", importReq.RawQuery)
	}
	if importReq.Header.Get("Authorization") != "Bearer token" || importReq.Header.Get("X-Apifox-Version") != "2024-01-20" {
		t.Fatalf("导入 headers 错误: %+v", importReq.Header)
	}
	if !strings.HasPrefix(importReq.ContentType, "application/json") {
		t.Fatalf("导入 Content-Type 错误: %s", importReq.ContentType)
	}

	var body map[string]any
	if err := json.Unmarshal(importReq.Body, &body); err != nil {
		t.Fatalf("解析导入体失败: %v, body=%s", err, importReq.Body)
	}
	if body["importFormat"] != "openapi" || body["data"] != string(swaggerBytes) {
		t.Fatalf("导入基础字段错误: %+v", body)
	}
	if body["apiOverwriteMode"] != "ignore" || body["schemaOverwriteMode"] != "ignore" {
		t.Fatalf("默认覆盖模式错误: %+v", body)
	}
	if body["syncApiFolder"] != false || body["importBasePath"] != false {
		t.Fatalf("布尔字段错误: %+v", body)
	}
	if body["apiFolderId"] != "3" {
		t.Fatalf("应匹配父目录下的同名子目录，apiFolderId 期望 3，实际 %v", body["apiFolderId"])
	}
}

func TestSyncSwaggerJsonBytesToApifoxCreateFolders(t *testing.T) {
	recorder := &requestRecorder{}
	createCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := recorder.record(r)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/p1/api-detail-folders":
			writeJSON(w, successResult([]map[string]any{}))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/p1/api-folders":
			createCalls++
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
				t.Errorf("创建目录 Content-Type 错误: %s", r.Header.Get("Content-Type"))
			}
			form, err := url.ParseQuery(string(body))
			if err != nil {
				t.Errorf("创建目录表单无法解析: %v, body=%s", err, body)
			}
			if strings.Contains(string(body), "新建") {
				t.Errorf("中文目录名应做 URL 编码，实际 body=%s", body)
			}
			switch {
			case form.Get("name") == "新建 目录" && form.Get("parentId") == "0":
				writeJSON(w, successResult(map[string]any{"id": 11}))
			case form.Get("name") == "子目录" && form.Get("parentId") == "11":
				writeJSON(w, successResult(map[string]any{"id": 22}))
			default:
				t.Errorf("创建目录表单内容错误: %v", form)
				writeJSON(w, failedResult("unexpected folder"))
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/p1/import-data":
			writeJSON(w, successResult(map[string]any{}))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	swaggerBytes := []byte(`{"swagger":"2.0","info":{},"paths":{}}`)
	req := &SyncToApifoxRequest{
		ProjectId:           "p1",
		AccessToken:         "token",
		ApiOverwriteMode:    ApiOverwriteModeMethodAndPath,
		SchemaOverwriteMode: SchemaOverwriteModeBoth,
		SyncApiFolder:       true,
		ImportBasePath:      true,
		ApiFolderPath:       " 新建 目录//子目录/ ",
		BaseUrl:             server.URL,
	}

	if err := SyncSwaggerJsonBytesToApifox(req, swaggerBytes); err != nil {
		t.Fatalf("同步失败: %v", err)
	}
	if createCalls != 2 {
		t.Fatalf("创建目录次数错误，期望 2，实际 %d", createCalls)
	}

	requests := recorder.all()
	if len(requests) != 4 {
		t.Fatalf("请求数量错误，期望 4，实际 %d: %+v", len(requests), requests)
	}
	if requests[0].Method != http.MethodGet {
		t.Fatalf("首个请求应为获取目录列表: %+v", requests[0])
	}
	if requests[1].Method != http.MethodPost || requests[2].Method != http.MethodPost || requests[3].Method != http.MethodPost {
		t.Fatalf("后续请求方法错误: %+v", requests)
	}

	// 第一个创建请求应为已编码的表单，且不包含未编码中文
	firstCreateBody := string(requests[1].Body)
	if !strings.Contains(firstCreateBody, "name=%E6%96%B0%E5%BB%BA+%E7%9B%AE%E5%BD%95") {
		t.Fatalf("中文目录名编码错误: %s", firstCreateBody)
	}
	if !strings.Contains(firstCreateBody, "parentId=0") {
		t.Fatalf("根目录 parentId 错误: %s", firstCreateBody)
	}
	secondCreateForm, _ := url.ParseQuery(string(requests[2].Body))
	if secondCreateForm.Get("name") != "子目录" || secondCreateForm.Get("parentId") != "11" {
		t.Fatalf("二级目录创建参数错误: %v", secondCreateForm)
	}

	var body map[string]any
	if err := json.Unmarshal(requests[3].Body, &body); err != nil {
		t.Fatalf("解析导入体失败: %v", err)
	}
	if body["apiFolderId"] != "22" {
		t.Fatalf("apiFolderId 错误: %v", body["apiFolderId"])
	}
	if body["apiOverwriteMode"] != "methodAndPath" || body["schemaOverwriteMode"] != "both" {
		t.Fatalf("覆盖模式错误: %+v", body)
	}
	if body["syncApiFolder"] != true || body["importBasePath"] != true {
		t.Fatalf("布尔字段错误: %+v", body)
	}
}

func TestSyncSwaggerJsonBytesToApifoxNoFolder(t *testing.T) {
	for _, folderPath := range []string{"", " / ", "///"} {
		t.Run("folderPath="+folderPath, func(t *testing.T) {
			recorder := &requestRecorder{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				recorder.record(r)
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/projects/p1/import-data" {
					t.Errorf("无目录时不应请求该接口: %s %s", r.Method, r.URL.String())
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writeJSON(w, successResult(map[string]any{}))
			}))
			defer server.Close()

			req := &SyncToApifoxRequest{
				ProjectId:     "p1",
				AccessToken:   "token",
				ApiFolderPath: folderPath,
				BaseUrl:       server.URL,
			}
			if err := SyncSwaggerJsonBytesToApifox(req, []byte(`{"swagger":"2.0"}`)); err != nil {
				t.Fatalf("同步失败: %v", err)
			}
			requests := recorder.all()
			if len(requests) != 1 {
				t.Fatalf("请求数量错误，期望 1，实际 %d", len(requests))
			}
			var body map[string]any
			if err := json.Unmarshal(requests[0].Body, &body); err != nil {
				t.Fatalf("解析导入体失败: %v", err)
			}
			if _, ok := body["apiFolderId"]; ok {
				t.Fatalf("无目录时不应传递 apiFolderId: %+v", body)
			}
		})
	}
}

func TestSyncSwaggerJsonBytesToApifoxValidation(t *testing.T) {
	recorder := &requestRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.record(r)
		writeJSON(w, successResult(nil))
	}))
	defer server.Close()

	validReq := func() *SyncToApifoxRequest {
		return &SyncToApifoxRequest{ProjectId: "p1", AccessToken: "token", BaseUrl: server.URL}
	}
	validBytes := []byte(`{"swagger":"2.0"}`)

	cases := []struct {
		name      string
		req       *SyncToApifoxRequest
		bytes     []byte
		wantError string
	}{
		{name: "nil request", req: nil, bytes: validBytes, wantError: "同步请求不能为空"},
		{name: "missing project", req: &SyncToApifoxRequest{AccessToken: "token", BaseUrl: server.URL}, bytes: validBytes, wantError: "ProjectId 不能为空"},
		{name: "missing token", req: &SyncToApifoxRequest{ProjectId: "p1", BaseUrl: server.URL}, bytes: validBytes, wantError: "AccessToken 不能为空"},
		{name: "invalid api mode", req: &SyncToApifoxRequest{ProjectId: "p1", AccessToken: "token", ApiOverwriteMode: "bad", BaseUrl: server.URL}, bytes: validBytes, wantError: "ApiOverwriteMode"},
		{name: "invalid schema mode", req: &SyncToApifoxRequest{ProjectId: "p1", AccessToken: "token", SchemaOverwriteMode: "bad", BaseUrl: server.URL}, bytes: validBytes, wantError: "SchemaOverwriteMode"},
		{name: "empty bytes", req: validReq(), bytes: []byte(" \n\t "), wantError: "内容不能为空"},
		{name: "invalid json", req: validReq(), bytes: []byte("{"), wantError: "不是合法的 JSON"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := SyncSwaggerJsonBytesToApifox(tc.req, tc.bytes)
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("期望错误包含 %q，实际: %v", tc.wantError, err)
			}
		})
	}
	if len(recorder.all()) != 0 {
		t.Fatalf("参数校验失败时不应发起请求，实际: %+v", recorder.all())
	}
}

func TestSyncSwaggerJsonBytesToApifoxRemoteErrors(t *testing.T) {
	t.Run("detail folders business error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, failedResult("token 失效"))
		}))
		defer server.Close()
		req := &SyncToApifoxRequest{ProjectId: "p1", AccessToken: "token", ApiFolderPath: "A", BaseUrl: server.URL}
		err := SyncSwaggerJsonBytesToApifox(req, []byte(`{"swagger":"2.0"}`))
		if err == nil || !strings.Contains(err.Error(), "获取 apifox 目录列表失败") || !strings.Contains(err.Error(), "token 失效") {
			t.Fatalf("错误信息错误: %v", err)
		}
	})

	t.Run("detail folders invalid json", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "not-json")
		}))
		defer server.Close()
		req := &SyncToApifoxRequest{ProjectId: "p1", AccessToken: "token", ApiFolderPath: "A", BaseUrl: server.URL}
		err := SyncSwaggerJsonBytesToApifox(req, []byte(`{"swagger":"2.0"}`))
		if err == nil || !strings.Contains(err.Error(), "解析 apifox 响应失败") {
			t.Fatalf("错误信息错误: %v", err)
		}
	})

	t.Run("create folder business error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				writeJSON(w, successResult([]map[string]any{}))
				return
			}
			writeJSON(w, failedResult("无权创建"))
		}))
		defer server.Close()
		req := &SyncToApifoxRequest{ProjectId: "p1", AccessToken: "token", ApiFolderPath: "新建", BaseUrl: server.URL}
		err := SyncSwaggerJsonBytesToApifox(req, []byte(`{"swagger":"2.0"}`))
		if err == nil || !strings.Contains(err.Error(), "创建 apifox 目录[新建]失败") || !strings.Contains(err.Error(), "无权创建") {
			t.Fatalf("错误信息错误: %v", err)
		}
	})

	t.Run("create folder invalid id", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				writeJSON(w, successResult([]map[string]any{}))
				return
			}
			writeJSON(w, successResult(map[string]any{"id": 0}))
		}))
		defer server.Close()
		req := &SyncToApifoxRequest{ProjectId: "p1", AccessToken: "token", ApiFolderPath: "新建", BaseUrl: server.URL}
		err := SyncSwaggerJsonBytesToApifox(req, []byte(`{"swagger":"2.0"}`))
		if err == nil || !strings.Contains(err.Error(), "未返回有效的目录 ID") {
			t.Fatalf("错误信息错误: %v", err)
		}
	})

	t.Run("import business error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, failedResult("导入格式错误"))
		}))
		defer server.Close()
		req := &SyncToApifoxRequest{ProjectId: "p1", AccessToken: "token", BaseUrl: server.URL}
		err := SyncSwaggerJsonBytesToApifox(req, []byte(`{"swagger":"2.0"}`))
		if err == nil || !strings.Contains(err.Error(), "导入 apifox 接口失败") || !strings.Contains(err.Error(), "导入格式错误") {
			t.Fatalf("错误信息错误: %v", err)
		}
	})

	t.Run("import failed without message", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"success":false}`)
		}))
		defer server.Close()
		req := &SyncToApifoxRequest{ProjectId: "p1", AccessToken: "token", BaseUrl: server.URL}
		err := SyncSwaggerJsonBytesToApifox(req, []byte(`{"swagger":"2.0"}`))
		if err == nil || !strings.Contains(err.Error(), "响应:") {
			t.Fatalf("错误信息错误: %v", err)
		}
	})

	t.Run("http error status", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "server error")
		}))
		defer server.Close()
		req := &SyncToApifoxRequest{ProjectId: "p1", AccessToken: "token", BaseUrl: server.URL}
		err := SyncSwaggerJsonBytesToApifox(req, []byte(`{"swagger":"2.0"}`))
		if err == nil || !strings.Contains(err.Error(), "500") || !strings.Contains(err.Error(), "server error") {
			t.Fatalf("错误信息错误: %v", err)
		}
	})
}

func TestSyncRequestApisToApifox(t *testing.T) {
	recorder := &requestRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.record(r)
		writeJSON(w, successResult(map[string]any{}))
	}))
	defer server.Close()

	req := &SyncToApifoxRequest{
		Title:       "自定义标题",
		Description: "自定义描述",
		Version:     "v9.0.0",
		ProjectId:   "p1",
		AccessToken: "token",
		BaseUrl:     server.URL,
	}
	apis := []*wrapper.RequestApi{
		{
			Method:         "GET",
			BasePath:       "/test",
			RelativePath:   "/get",
			Remark:         "测试get接口",
			RequestObject:  &userQuery{},
			ResponseObject: &resultResp{},
		},
	}

	if err := SyncRequestApisToApifox(req, apis); err != nil {
		t.Fatalf("同步接口失败: %v", err)
	}
	requests := recorder.all()
	if len(requests) != 1 {
		t.Fatalf("请求数量错误: %d", len(requests))
	}

	var body map[string]any
	if err := json.Unmarshal(requests[0].Body, &body); err != nil {
		t.Fatalf("解析导入体失败: %v", err)
	}
	swaggerText, _ := body["data"].(string)
	var doc map[string]any
	if err := json.Unmarshal([]byte(swaggerText), &doc); err != nil {
		t.Fatalf("导入的 swagger 文档不是合法 JSON: %v", err)
	}
	if doc["swagger"] != "2.0" {
		t.Fatalf("swagger 版本错误: %+v", doc)
	}
	info, _ := doc["info"].(map[string]any)
	if info["title"] != "自定义标题" || info["description"] != "自定义描述" || info["version"] != "v9.0.0" {
		t.Fatalf("swagger info 错误: %+v", info)
	}
	paths, _ := doc["paths"].(map[string]any)
	if _, ok := paths["/test/get"]; !ok {
		t.Fatalf("缺少接口路径: %+v", paths)
	}

	if err := SyncRequestApisToApifox(req, nil); err != nil {
		t.Fatalf("空接口列表不应返回错误: %v", err)
	}
	if len(recorder.all()) != 1 {
		t.Fatalf("空接口列表不应发起请求")
	}

	if err := SyncRequestApisToApifox(nil, apis); err == nil || !strings.Contains(err.Error(), "同步请求不能为空") {
		t.Fatalf("nil 请求应报错，实际: %v", err)
	}
}

func TestSyncSwaggerJsonFileToApifox(t *testing.T) {
	recorder := &requestRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.record(r)
		writeJSON(w, successResult(map[string]any{}))
	}))
	defer server.Close()

	filePath := filepath.Join(t.TempDir(), "openapi.json")
	fileContent := `{"swagger":"2.0","info":{"title":"file"},"paths":{}}`
	if err := os.WriteFile(filePath, []byte(fileContent), 0o644); err != nil {
		t.Fatalf("写临时文件失败: %v", err)
	}

	req := &SyncToApifoxRequest{ProjectId: "p1", AccessToken: "token", BaseUrl: server.URL}
	if err := SyncSwaggerJsonFileToApifox(req, filePath); err != nil {
		t.Fatalf("文件同步失败: %v", err)
	}
	requests := recorder.all()
	if len(requests) != 1 {
		t.Fatalf("请求数量错误: %d", len(requests))
	}
	var body map[string]any
	if err := json.Unmarshal(requests[0].Body, &body); err != nil {
		t.Fatalf("解析导入体失败: %v", err)
	}
	if body["data"] != fileContent {
		t.Fatalf("导入内容与文件不一致")
	}

	if err := SyncSwaggerJsonFileToApifox(req, filepath.Join(t.TempDir(), "missing.json")); err == nil || !strings.Contains(err.Error(), "读取 swagger 文件") {
		t.Fatalf("缺失文件应报错，实际: %v", err)
	}
	if err := SyncSwaggerJsonFileToApifox(nil, filePath); err == nil || !strings.Contains(err.Error(), "同步请求不能为空") {
		t.Fatalf("nil 请求应报错，实际: %v", err)
	}
}

func TestSyncRequestApisToApifoxDefault(t *testing.T) {
	t.Run("missing env", func(t *testing.T) {
		t.Setenv("APIFOX_PROJECT_ID", "")
		t.Setenv("APIFOX_ACCESS_TOKEN", "")
		err := SyncRequestApisToApifoxDefault("目录")
		if err == nil || !strings.Contains(err.Error(), "APIFOX_PROJECT_ID") {
			t.Fatalf("缺少环境变量应报错，实际: %v", err)
		}
	})

	t.Run("success", func(t *testing.T) {
		recorder := &requestRecorder{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body := recorder.record(r)
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects/p1/api-detail-folders":
				writeJSON(w, successResult([]map[string]any{
					{"id": 8, "name": "默认目录", "parentId": "0"},
				}))
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/p1/import-data":
				var payload map[string]any
				if err := json.Unmarshal(body, &payload); err != nil {
					t.Errorf("解析导入体失败: %v", err)
				}
				if payload["apiFolderId"] != "8" || payload["apiOverwriteMode"] != "methodAndPath" || payload["schemaOverwriteMode"] != "both" {
					t.Errorf("默认同步参数错误: %+v", payload)
				}
				writeJSON(w, successResult(map[string]any{}))
			default:
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer server.Close()

		oldBaseUrl := apifoxBaseUrl
		apifoxBaseUrl = server.URL
		defer func() { apifoxBaseUrl = oldBaseUrl }()

		oldRequestApis := wrapper.RequestApis
		wrapper.RequestApis = []*wrapper.RequestApi{
			{
				Method:       http.MethodGet,
				BasePath:     "/default",
				RelativePath: "/get",
				Remark:       "默认同步接口",
			},
		}
		defer func() { wrapper.RequestApis = oldRequestApis }()

		t.Setenv("APIFOX_PROJECT_ID", "p1")
		t.Setenv("APIFOX_ACCESS_TOKEN", "token")

		if err := SyncRequestApisToApifoxDefault("默认目录"); err != nil {
			t.Fatalf("默认同步失败: %v", err)
		}
		if len(recorder.all()) != 2 {
			t.Fatalf("请求数量错误，期望 2，实际 %d", len(recorder.all()))
		}
	})
}

func TestLoadDotEnv(t *testing.T) {
	tempDir := t.TempDir()
	resourcesDir := filepath.Join(tempDir, "resources")
	if err := os.MkdirAll(resourcesDir, 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	dotEnvContent := "APIFOX_DOTENV_TEST_KEY=hello\n"
	if err := os.WriteFile(filepath.Join(resourcesDir, ".env"), []byte(dotEnvContent), 0o644); err != nil {
		t.Fatalf("写 .env 失败: %v", err)
	}

	t.Chdir(tempDir)
	oldValue, existed := os.LookupEnv("APIFOX_DOTENV_TEST_KEY")
	if err := os.Unsetenv("APIFOX_DOTENV_TEST_KEY"); err != nil {
		t.Fatalf("清理环境变量失败: %v", err)
	}
	t.Cleanup(func() {
		if existed {
			_ = os.Setenv("APIFOX_DOTENV_TEST_KEY", oldValue)
		} else {
			_ = os.Unsetenv("APIFOX_DOTENV_TEST_KEY")
		}
	})

	loadDotEnv()
	if got := os.Getenv("APIFOX_DOTENV_TEST_KEY"); got != "hello" {
		t.Fatalf(".env 未加载，期望 hello，实际 %q", got)
	}
}

func TestFindDirUpward(t *testing.T) {
	tempDir := t.TempDir()
	nested := filepath.Join(tempDir, "a", "b")
	if err := os.MkdirAll(filepath.Join(tempDir, "resources"), 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	t.Chdir(nested)

	if got := findDirUpward("resources"); got != filepath.Join(tempDir, "resources") {
		t.Fatalf("向上查找目录错误: %s", got)
	}
	if got := findDirUpward("not-exists"); got != "" {
		t.Fatalf("不存在的目录应返回空: %s", got)
	}
	if got := findDirUpward(filepath.Join(tempDir, "resources")); got != filepath.Join(tempDir, "resources") {
		t.Fatalf("绝对路径查找错误: %s", got)
	}
	if got := findDirUpward(filepath.Join(tempDir, "not-exists")); got != "" {
		t.Fatalf("不存在的绝对路径应返回空: %s", got)
	}
}

func TestResponseSnippet(t *testing.T) {
	short := "  hello  "
	if got := responseSnippet([]byte(short)); got != "hello" {
		t.Fatalf("短文本裁剪错误: %q", got)
	}
	long := strings.Repeat("中", 300)
	got := responseSnippet([]byte(long))
	if !strings.HasSuffix(got, "...") || len([]rune(got)) != 259 {
		t.Fatalf("长文本裁剪错误，长度 %d: %q", len([]rune(got)), got)
	}
}

func TestSplitApiFolderPath(t *testing.T) {
	cases := []struct {
		input string
		want  []string
	}{
		{"", nil},
		{"/", nil},
		{" / / ", nil},
		{"a/b", []string{"a", "b"}},
		{"/a//b/", []string{"a", "b"}},
		{`a\b\c`, []string{"a", "b", "c"}},
		{" 测试1 / 测试2 ", []string{"测试1", "测试2"}},
	}
	for _, tc := range cases {
		got := splitApiFolderPath(tc.input)
		if len(got) != len(tc.want) {
			t.Fatalf("splitApiFolderPath(%q) = %v, want %v", tc.input, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("splitApiFolderPath(%q) = %v, want %v", tc.input, got, tc.want)
			}
		}
	}
}

func TestNoSensitiveTokenInError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"success":false,"message":"bad"}`)
	}))
	defer server.Close()

	const secret = "secret-token-should-not-leak"
	req := &SyncToApifoxRequest{ProjectId: "p1", AccessToken: secret, BaseUrl: server.URL}
	err := SyncSwaggerJsonBytesToApifox(req, []byte(`{"swagger":"2.0"}`))
	if err == nil {
		t.Fatal("期望返回错误")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("错误信息泄露了 AccessToken: %v", err)
	}
	if !bytes.Contains([]byte(err.Error()), []byte("bad")) {
		t.Fatalf("错误信息缺少服务端消息: %v", err)
	}
}
