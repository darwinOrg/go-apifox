package apifox

import (
	"encoding/json"
	"net"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/darwinOrg/go-web/wrapper"
	"github.com/go-openapi/spec"
)

type queryBase struct {
	PageNum int `form:"pageNum" binding:"required" remark:"页码" title:"页码标题"`
}

type subQuery struct {
	Value string `form:"value" remark:"值"`
}

type userQuery struct {
	queryBase
	Name       string         `form:"user_name" json:"userName" remark:"用户名"`
	Tags       []string       `form:"tags" remark:"标签"`
	Nested     subQuery       `form:"nested"`
	Anything   any            `form:"anything"`
	Hidden     string         `json:"-"`
	NoFormTag  string         `json:"no_form_tag,omitempty" remark:"无form标签"`
	unexported string         //nolint:unused
	_          map[string]int //nolint:unused
}

type bodyBase struct {
	Id int64 `json:"id" binding:"required" remark:"id"`
}

type bodyReq struct {
	*bodyBase
	Name      string          `json:"name" binding:"required" title:"名称" remark:"用户名称"`
	Age       int             `json:"age" binding:"required_if=Name x" remark:"年龄"`
	Ignored   string          `json:"-" remark:"忽略"`
	CreatedAt time.Time       `json:"createdAt" remark:"创建时间"`
	Raw       []byte          `json:"raw,omitempty" remark:"原始数据"`
	Extra     map[string]int  `json:"extra" remark:"扩展"`
	Avatar    json.RawMessage `json:"avatar" remark:"头像"`
	IP        net.IP          `json:"ip" remark:"IP"`
	OptName   string          `json:",omitempty" remark:"opt"`
	Dash      string          `json:"-," remark:"dash"`
	private   string          //nolint:unused
}

type resultResp struct {
	Code int      `json:"code" remark:"状态码"`
	Data *bodyReq `json:"data" remark:"数据"`
}

type selfNode struct {
	Name     string      `json:"name"`
	Parent   *selfNode   `json:"parent"`
	Children []*selfNode `json:"children"`
}

type treeNode struct {
	Value    string     `json:"value"`
	Children []treeNode `json:"children"`
}

type NamedTaggedEmbed struct {
	Addr string `json:"addr"`
}

type taggedEmbedReq struct {
	NamedTaggedEmbed `json:"nested"` // 带命名 tag 的嵌入按普通嵌套字段处理
}

type SkippedEmbed struct {
	Skipped string `json:"skipped"`
}

type excludedEmbedReq struct {
	SkippedEmbed `json:"-"`
	Name         string `json:"name"`
}

type DashEmbed struct {
	Value string `json:"value"`
}

type dashEmbedReq struct {
	DashEmbed `json:"-,"`
}

type byteSlice []byte

func TestBuildSwaggerProps(t *testing.T) {
	apis := []*wrapper.RequestApi{
		{Method: "GET", BasePath: "/test", RelativePath: "/get", Remark: "测试get接口", RequestObject: &userQuery{}, ResponseObject: &resultResp{}},
		{Method: "POST", BasePath: "/test", RelativePath: "post", Remark: "测试post接口", RequestObject: &bodyReq{}, ResponseObject: &resultResp{}},
		{Method: "put", BasePath: "/test", RelativePath: "/post", Remark: "测试put接口", RequestObject: &bodyReq{}, ResponseObject: &resultResp{}},
		{Method: "GET", BasePath: "/users/:id", RelativePath: "orders/*rest", Remark: "路径参数接口", RequestObject: &userQuery{}, ResponseObject: &resultResp{}},
		{Method: "DELETE", BasePath: "/users/:id", RelativePath: "", Remark: "删除接口", RequestObject: &userQuery{}},
		{Method: "TRACE", BasePath: "/ignore", RelativePath: "", Remark: "不支持的方法"},
		nil,
	}

	req := &ExportSwaggerRequest{RequestApis: apis}
	props := BuildSwaggerProps(req)

	if req.Title != "" || req.Description != "" || req.Version != "" {
		t.Fatalf("BuildSwaggerProps 不应修改调用方入参: %+v", req)
	}
	if props.Swagger != "2.0" {
		t.Fatalf("swagger 版本错误: %s", props.Swagger)
	}
	if props.Info == nil || props.Info.Title != "接口文档" || props.Info.Description != "接口描述" || props.Info.Version != "v1.0.0" {
		t.Fatalf("默认 info 错误: %+v", props.Info)
	}
	if props.Paths == nil {
		t.Fatal("paths 不能为空")
	}

	paths := props.Paths.Paths
	if len(paths) != 4 {
		t.Fatalf("paths 数量错误，期望 4，实际 %d: %v", len(paths), paths)
	}
	if _, ok := paths["/ignore"]; ok {
		t.Fatal("不支持的 HTTP 方法不应生成 path")
	}

	getItem := paths["/test/get"]
	if getItem.Get == nil || getItem.Post != nil {
		t.Fatalf("/test/get 操作错误: %+v", getItem)
	}
	getOp := getItem.Get
	if getOp.Summary != "测试get接口" || getOp.Description != "测试get接口" {
		t.Fatalf("get 接口描述错误: %+v", getOp)
	}
	if !slices.Equal(getOp.Consumes, []string{"application/json"}) || !slices.Equal(getOp.Produces, []string{"application/json"}) {
		t.Fatalf("consumes/produces 错误: %+v", getOp)
	}

	var queryNames []string
	for _, p := range getOp.Parameters {
		if p.In != "query" {
			t.Fatalf("GET 接口出现非 query 参数: %+v", p)
		}
		queryNames = append(queryNames, p.Name)
	}
	wantNames := []string{"no_form_tag", "pageNum", "tags", "user_name"}
	if !slices.Equal(queryNames, wantNames) {
		t.Fatalf("query 参数顺序/名称错误，期望 %v，实际 %v", wantNames, queryNames)
	}

	pageNum := findParam(t, getOp.Parameters, "pageNum", "query")
	if pageNum.Type != "integer" || !pageNum.Required || pageNum.Description != "页码" {
		t.Fatalf("pageNum 参数错误: %+v", pageNum)
	}
	userName := findParam(t, getOp.Parameters, "user_name", "query")
	if userName.Type != "string" || userName.Required || userName.Description != "用户名" {
		t.Fatalf("user_name 参数错误: %+v", userName)
	}
	tags := findParam(t, getOp.Parameters, "tags", "query")
	if tags.Type != "array" || tags.Items == nil || tags.Items.Type != "string" || tags.CollectionFormat != "multi" || tags.Required {
		t.Fatalf("tags 参数错误: %+v", tags)
	}
	noFormTag := findParam(t, getOp.Parameters, "no_form_tag", "query")
	if noFormTag.Type != "string" || noFormTag.Description != "无form标签" {
		t.Fatalf("no_form_tag 参数错误: %+v", noFormTag)
	}
	for _, skipped := range []string{"nested", "anything", "Hidden", "hidden", "internal"} {
		if hasParam(getOp.Parameters, skipped, "query") {
			t.Fatalf("不应包含 query 参数 %s", skipped)
		}
	}

	postItem := paths["/test/post"]
	if postItem.Post == nil || postItem.Put == nil {
		t.Fatalf("同路径多方法未合并: %+v", postItem)
	}
	if postItem.Post.Summary != "测试post接口" || postItem.Put.Summary != "测试put接口" {
		t.Fatalf("同路径多方法内容错误: post=%+v put=%+v", postItem.Post, postItem.Put)
	}

	bodyParam := findParam(t, postItem.Post.Parameters, "body", "body")
	if !bodyParam.Required || bodyParam.Schema == nil {
		t.Fatalf("body 参数错误: %+v", bodyParam)
	}
	bodySchema := bodyParam.Schema
	if bodySchema.ID != "bodyReq_Body_" {
		t.Fatalf("body schema ID 错误: %s", bodySchema.ID)
	}
	if !slices.Equal(bodySchema.Type, []string{"object"}) {
		t.Fatalf("body schema type 错误: %v", bodySchema.Type)
	}

	required := append([]string(nil), bodySchema.Required...)
	slices.Sort(required)
	if !slices.Equal(required, []string{"age", "id", "name"}) {
		t.Fatalf("body required 错误: %v", bodySchema.Required)
	}

	for _, excluded := range []string{"Ignored", "private", "bodyBase", "BodyBase"} {
		if _, ok := bodySchema.Properties[excluded]; ok {
			t.Fatalf("body schema 不应包含属性 %s", excluded)
		}
	}

	nameProp := mustProp(t, bodySchema, "name")
	if nameProp.Type[0] != "string" || nameProp.Title != "名称" || nameProp.Description != "用户名称" {
		t.Fatalf("name 属性错误: %+v", nameProp)
	}
	idProp := mustProp(t, bodySchema, "id")
	if idProp.Type[0] != "integer" || idProp.Description != "id" {
		t.Fatalf("嵌入字段 id 错误: %+v", idProp)
	}
	createdAt := mustProp(t, bodySchema, "createdAt")
	if createdAt.Type[0] != "string" || createdAt.Format != "date-time" || createdAt.Description != "创建时间" {
		t.Fatalf("createdAt 属性错误: %+v", createdAt)
	}
	raw := mustProp(t, bodySchema, "raw")
	if raw.Type[0] != "string" || raw.Format != "byte" {
		t.Fatalf("raw 属性错误: %+v", raw)
	}
	extra := mustProp(t, bodySchema, "extra")
	if extra.Type[0] != "object" || extra.AdditionalProperties == nil || !extra.AdditionalProperties.Allows ||
		extra.AdditionalProperties.Schema == nil || extra.AdditionalProperties.Schema.Type[0] != "integer" {
		t.Fatalf("extra 属性错误: %+v", extra)
	}
	avatar := mustProp(t, bodySchema, "avatar")
	if len(avatar.Type) != 0 || avatar.Description != "头像" {
		t.Fatalf("avatar 属性错误: %+v", avatar)
	}
	ip := mustProp(t, bodySchema, "ip")
	if ip.Type[0] != "string" || ip.Description != "IP" {
		t.Fatalf("ip 属性错误: %+v", ip)
	}
	optName := mustProp(t, bodySchema, "optName")
	if optName.Description != "opt" {
		t.Fatalf("optName 属性错误: %+v", optName)
	}
	dash := mustProp(t, bodySchema, "-")
	if dash.Description != "dash" {
		t.Fatalf("json:\"-,\" 属性错误: %+v", dash)
	}
	if len(bodySchema.Properties) != 10 {
		t.Fatalf("body 属性数量错误，期望 10，实际 %d: %+v", len(bodySchema.Properties), bodySchema.Properties)
	}

	okResp, ok := postItem.Post.Responses.StatusCodeResponses[200]
	if !ok {
		t.Fatalf("缺少 200 响应: %+v", postItem.Post.Responses)
	}
	if okResp.Description != "成功" || okResp.Schema == nil {
		t.Fatalf("200 响应错误: %+v", okResp)
	}
	codeProp := mustProp(t, okResp.Schema, "code")
	if codeProp.Type[0] != "integer" {
		t.Fatalf("响应 code 属性错误: %+v", codeProp)
	}
	dataProp := mustProp(t, okResp.Schema, "data")
	if dataProp.ID != "bodyReq_Body_" {
		t.Fatalf("响应 data schema 错误: %+v", dataProp)
	}
	mustProp(t, &dataProp, "name")

	pathItem := paths["/users/{id}/orders/{rest}"]
	if pathItem.Get == nil {
		t.Fatalf("路径参数接口未生成: %+v", pathItem)
	}
	idParam := findParam(t, pathItem.Get.Parameters, "id", "path")
	if !idParam.Required || idParam.Type != "string" {
		t.Fatalf("path 参数 id 错误: %+v", idParam)
	}
	restParam := findParam(t, pathItem.Get.Parameters, "rest", "path")
	if !restParam.Required || restParam.Type != "string" {
		t.Fatalf("path 参数 rest 错误: %+v", restParam)
	}
	findParam(t, pathItem.Get.Parameters, "user_name", "query")

	deleteItem := paths["/users/{id}"]
	if deleteItem.Delete == nil {
		t.Fatalf("DELETE 接口未生成: %+v", deleteItem)
	}
	findParam(t, deleteItem.Delete.Parameters, "id", "path")
	findParam(t, deleteItem.Delete.Parameters, "pageNum", "query")

	if _, err := json.Marshal(props); err != nil {
		t.Fatalf("swagger 文档无法序列化: %v", err)
	}
}

func TestBuildSwaggerPropsCustomInfoAndNil(t *testing.T) {
	props := BuildSwaggerProps(&ExportSwaggerRequest{
		Title:       "自定义标题",
		Description: "自定义描述",
		Version:     "v2.3.4",
	})
	if props.Info.Title != "自定义标题" || props.Info.Description != "自定义描述" || props.Info.Version != "v2.3.4" {
		t.Fatalf("自定义 info 未生效: %+v", props.Info)
	}
	if props.Paths == nil || len(props.Paths.Paths) != 0 {
		t.Fatalf("空接口列表应生成空 paths: %+v", props.Paths)
	}

	nilProps := BuildSwaggerProps(nil)
	if nilProps.Swagger != "2.0" || nilProps.Info == nil || nilProps.Info.Title != "接口文档" {
		t.Fatalf("nil 请求默认值错误: %+v", nilProps)
	}
	if _, err := json.Marshal(nilProps); err != nil {
		t.Fatalf("nil 请求生成的文档无法序列化: %v", err)
	}
}

func TestCreateSchemaForObject(t *testing.T) {
	if schema := CreateSchemaForObject(nil); schema != nil {
		t.Fatalf("nil 对象应返回 nil schema: %+v", schema)
	}

	cases := []struct {
		name       string
		obj        any
		wantType   string
		wantFormat string
	}{
		{"string", "x", "string", ""},
		{"bool", true, "boolean", ""},
		{"int64", int64(1), "integer", ""},
		{"uintptr", uintptr(1), "integer", ""},
		{"float64", 1.5, "number", ""},
		{"bytes", []byte("x"), "string", "byte"},
		{"namedBytes", byteSlice("x"), "string", "byte"},
		{"time", time.Time{}, "string", "date-time"},
		{"textMarshaler", net.IP{127, 0, 0, 1}, "string", ""},
		{"jsonMarshaler", json.RawMessage(`{}`), "", ""},
		{"slice", []string{"a"}, "array", ""},
		{"array", [2]int{1, 2}, "array", ""},
		{"map", map[string]int{"a": 1}, "object", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			schema := CreateSchemaForObject(tc.obj)
			if schema == nil {
				t.Fatal("schema 不能为空")
			}
			gotType := ""
			if len(schema.Type) > 0 {
				gotType = schema.Type[0]
			}
			if gotType != tc.wantType || schema.Format != tc.wantFormat {
				t.Fatalf("类型错误，期望 (%s,%s)，实际 (%s,%s)", tc.wantType, tc.wantFormat, gotType, schema.Format)
			}
		})
	}

	sliceSchema := CreateSchemaForObject([]string{})
	if sliceSchema.Items == nil || sliceSchema.Items.Schema == nil || sliceSchema.Items.Schema.Type[0] != "string" {
		t.Fatalf("slice items 错误: %+v", sliceSchema)
	}

	arrSchema := CreateSchemaForObject([2]int{})
	if arrSchema.Items == nil || arrSchema.Items.Schema == nil || arrSchema.Items.Schema.Type[0] != "integer" {
		t.Fatalf("array items 错误: %+v", arrSchema)
	}

	mapSchema := CreateSchemaForObject(map[string]int{})
	if mapSchema.AdditionalProperties == nil || !mapSchema.AdditionalProperties.Allows ||
		mapSchema.AdditionalProperties.Schema == nil || mapSchema.AdditionalProperties.Schema.Type[0] != "integer" {
		t.Fatalf("map additionalProperties 错误: %+v", mapSchema)
	}
}

func TestCreateSchemaForObjectRecursiveAndEmbedded(t *testing.T) {
	nodeSchema := CreateSchemaForObject(&selfNode{})
	if nodeSchema == nil {
		t.Fatal("selfNode schema 不能为空")
	}
	if nodeSchema.ID != "selfNode_Body_" {
		t.Fatalf("selfNode ID 错误: %s", nodeSchema.ID)
	}
	parent := mustProp(t, nodeSchema, "parent")
	if len(parent.Type) == 0 || parent.Type[0] != "object" || len(parent.Properties) != 0 {
		t.Fatalf("循环引用 parent 应降级为空 object: %+v", parent)
	}
	children := mustProp(t, nodeSchema, "children")
	if children.Type[0] != "array" || children.Items == nil || children.Items.Schema == nil {
		t.Fatalf("children 应为数组: %+v", children)
	}
	if children.Items.Schema.Type[0] != "object" || len(children.Items.Schema.Properties) != 0 {
		t.Fatalf("循环引用 children items 应降级为空 object: %+v", children.Items.Schema)
	}

	treeSchema := CreateSchemaForObject(&treeNode{})
	childrenProp := mustProp(t, treeSchema, "children")
	if childrenProp.Items == nil || childrenProp.Items.Schema == nil || childrenProp.Items.Schema.Type[0] != "object" {
		t.Fatalf("treeNode children 错误: %+v", childrenProp)
	}

	taggedSchema := CreateSchemaForObject(taggedEmbedReq{})
	nested := mustProp(t, taggedSchema, "nested")
	if nested.Type[0] != "object" {
		t.Fatalf("带命名 tag 的嵌入应按嵌套字段处理: %+v", nested)
	}
	mustProp(t, &nested, "addr")
	if _, ok := taggedSchema.Properties["addr"]; ok {
		t.Fatal("带命名 tag 的嵌入字段不应被展平")
	}

	excludedSchema := CreateSchemaForObject(excludedEmbedReq{})
	if _, ok := excludedSchema.Properties["skipped"]; ok {
		t.Fatalf("json:\"-\" 嵌入字段应整体排除: %+v", excludedSchema.Properties)
	}
	mustProp(t, excludedSchema, "name")

	dashEmbedSchema := CreateSchemaForObject(dashEmbedReq{})
	dashEmbedProp := mustProp(t, dashEmbedSchema, "-")
	if dashEmbedProp.Type[0] != "object" {
		t.Fatalf("json:\"-,\" 嵌入应按命名嵌套字段处理: %+v", dashEmbedProp)
	}
	mustProp(t, &dashEmbedProp, "value")

	anySchema := CreateSchemaForObject(struct {
		Value any `json:"value"`
	}{})
	valueProp := mustProp(t, anySchema, "value")
	if len(valueProp.Type) != 0 {
		t.Fatalf("any 字段不应限定类型: %+v", valueProp)
	}
}

func TestBuildApiUrl(t *testing.T) {
	cases := []struct {
		basePath     string
		relativePath string
		want         string
	}{
		{"/api/", "/get", "/api/get"},
		{"", "post", "/post"},
		{"/a//b", "//c", "/a/b/c"},
		{"/users/:id", "/orders/:orderId", "/users/{id}/orders/{orderId}"},
		{"/files", "*filepath", "/files/{filepath}"},
		{"/", "", "/"},
		{"api", "", "/api"},
		{"", "", "/"},
		{"/x", "/", "/x/"},
		{"/users/:id", "", "/users/{id}"},
	}
	for _, tc := range cases {
		if got := buildApiUrl(tc.basePath, tc.relativePath); got != tc.want {
			t.Errorf("buildApiUrl(%q, %q) = %q, want %q", tc.basePath, tc.relativePath, got, tc.want)
		}
	}
}

func TestCreateSchemaForObjectDoesNotShareMutableSchema(t *testing.T) {
	first := CreateSchemaForObject(struct {
		Raw json.RawMessage `json:"raw" title:"a" remark:"da"`
	}{})
	second := CreateSchemaForObject(struct {
		Raw json.RawMessage `json:"raw"`
	}{})
	firstRaw := mustProp(t, first, "raw")
	secondRaw := mustProp(t, second, "raw")
	if firstRaw.Title != "a" || firstRaw.Description != "da" {
		t.Fatalf("first raw 元信息错误: %+v", firstRaw)
	}
	if secondRaw.Title != "" || secondRaw.Description != "" {
		t.Fatalf("schema 不应在字段间共享可变状态: %+v", secondRaw)
	}
}

func mustProp(t *testing.T, schema *spec.Schema, name string) spec.Schema {
	t.Helper()
	prop, ok := schema.Properties[name]
	if !ok {
		t.Fatalf("缺少属性 %s，现有属性: %v", name, reflect.ValueOf(schema.Properties).MapKeys())
	}
	return prop
}

func findParam(t *testing.T, params []spec.Parameter, name, in string) *spec.Parameter {
	t.Helper()
	for i := range params {
		if params[i].Name == name && params[i].In == in {
			return &params[i]
		}
	}
	t.Fatalf("缺少参数 %s(in=%s)，现有参数: %+v", name, in, params)
	return nil
}

func hasParam(params []spec.Parameter, name, in string) bool {
	for i := range params {
		if params[i].Name == name && params[i].In == in {
			return true
		}
	}
	return false
}
