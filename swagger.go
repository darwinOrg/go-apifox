package apifox

import (
	"encoding"
	"encoding/json"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/darwinOrg/go-web/wrapper"
	"github.com/go-openapi/spec"
)

const (
	exportContentTypeJSON = "application/json"
	defaultSchemaDepth    = 8
)

type ExportSwaggerRequest struct {
	Title       string
	Description string
	Version     string
	RequestApis []*wrapper.RequestApi
}

type tagPriority int

const (
	// tagFormFirst 用于 query / form 绑定：form > json > 字段名（首字母小写）。
	tagFormFirst tagPriority = iota
	// tagJsonOnly 用于 JSON body 与响应：json > 字段名（首字母小写）。
	tagJsonOnly
)

var (
	timeType          = reflect.TypeOf(time.Time{})
	uint8Type         = reflect.TypeOf(uint8(0))
	jsonMarshalerType = reflect.TypeOf((*json.Marshaler)(nil)).Elem()
	textMarshalerType = reflect.TypeOf((*encoding.TextMarshaler)(nil)).Elem()
	ginPathParamRe    = regexp.MustCompile(`[:*]([a-zA-Z0-9_]+)`)
	openApiParamRe    = regexp.MustCompile(`\{([a-zA-Z0-9_]+)\}`)
)

func BuildSwaggerProps(req *ExportSwaggerRequest) spec.SwaggerProps {
	if req == nil {
		req = &ExportSwaggerRequest{}
	}

	title := req.Title
	if title == "" {
		title = "接口文档"
	}
	description := req.Description
	if description == "" {
		description = "接口描述"
	}
	version := req.Version
	if version == "" {
		version = "v1.0.0"
	}

	return spec.SwaggerProps{
		Swagger: "2.0",
		Info: &spec.Info{
			InfoProps: spec.InfoProps{
				Title:       title,
				Description: description,
				Version:     version,
			},
		},
		Paths: buildApiPaths(req.RequestApis),
	}
}

// CreateSchemaForObject 为 JSON body / 响应对象生成 schema，字段名按 json tag 解析。
func CreateSchemaForObject(obj any) *spec.Schema {
	if obj == nil {
		return nil
	}
	return buildSchema(reflect.TypeOf(obj), defaultSchemaDepth, tagJsonOnly, map[reflect.Type]bool{})
}

func buildSchema(tpe reflect.Type, depth int, priority tagPriority, visiting map[reflect.Type]bool) *spec.Schema {
	if tpe == nil {
		return nil
	}
	for tpe.Kind() == reflect.Pointer {
		tpe = tpe.Elem()
	}

	if tpe == timeType {
		return &spec.Schema{SchemaProps: spec.SchemaProps{Type: []string{"string"}, Format: "date-time"}}
	}
	if implementsJSONMarshaler(tpe) {
		return &spec.Schema{} // 输出由 MarshalJSON 决定（如 json.RawMessage），不限定类型
	}
	if implementsTextMarshaler(tpe) {
		return schemaOfType("string")
	}
	// encoding/json 把 []byte 及其命名类型序列化为 base64 字符串
	if tpe.Kind() == reflect.Slice && tpe.Elem() == uint8Type {
		return &spec.Schema{SchemaProps: spec.SchemaProps{Type: []string{"string"}, Format: "byte"}}
	}

	switch tpe.Kind() {
	case reflect.String:
		return schemaOfType("string")
	case reflect.Bool:
		return schemaOfType("boolean")
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return schemaOfType("integer")
	case reflect.Float32, reflect.Float64:
		return schemaOfType("number")
	case reflect.Slice, reflect.Array:
		schema := schemaOfType("array")
		if depth > 0 {
			if itemSchema := buildSchema(tpe.Elem(), depth-1, priority, visiting); itemSchema != nil {
				schema.Items = &spec.SchemaOrArray{Schema: itemSchema}
			}
		}
		return schema
	case reflect.Map:
		schema := schemaOfType("object")
		if depth > 0 {
			if valueSchema := buildSchema(tpe.Elem(), depth-1, priority, visiting); valueSchema != nil {
				schema.AdditionalProperties = &spec.SchemaOrBool{Allows: true, Schema: valueSchema}
			}
		}
		return schema
	case reflect.Struct:
		if depth <= 0 || visiting[tpe] {
			return schemaOfType("object")
		}
		schema := buildStructSchema(tpe, depth, priority, visiting)
		// 保持与原实现一致，为命名结构体标记 ID，便于 Apifox 识别数据模型。
		if tpe.Name() != "" {
			schema.ID = tpe.Name() + "_Body_"
		}
		return schema
	case reflect.Interface:
		return &spec.Schema{} // any 可为任意 JSON，不限定类型
	default:
		return nil
	}
}

func buildStructSchema(tpe reflect.Type, depth int, priority tagPriority, visiting map[reflect.Type]bool) *spec.Schema {
	visiting[tpe] = true
	defer delete(visiting, tpe)

	properties := make(map[string]spec.Schema)
	var required []string
	addRequired := func(name string) {
		if !slices.Contains(required, name) {
			required = append(required, name)
		}
	}

	for i := 0; i < tpe.NumField(); i++ {
		field := tpe.Field(i)
		fieldType := field.Type
		for fieldType.Kind() == reflect.Pointer {
			fieldType = fieldType.Elem()
		}

		// 匿名嵌入的结构体字段展平到当前层，required 一并合并，兼容多层嵌入。
		// 需在 IsExported 判断前处理：嵌入类型本身可能未导出，但其导出字段会被 JSON 提升。
		if field.Anonymous && fieldType.Kind() == reflect.Struct && fieldType != timeType {
			tagged, skip := embeddedFieldTagState(field, priority)
			if skip {
				continue
			}
			if !tagged {
				if !visiting[fieldType] {
					embedSchema := buildStructSchema(fieldType, depth, priority, visiting)
					maps.Copy(properties, embedSchema.Properties)
					for _, name := range embedSchema.Required {
						addRequired(name)
					}
				}
				continue
			}
			// 带命名 tag：落到下方普通字段路径
		}

		if !field.IsExported() {
			continue
		}

		name := fieldName(field, priority)
		if name == "" {
			continue
		}

		property := buildSchema(field.Type, depth-1, priority, visiting)
		if property == nil {
			continue
		}
		property.Title = field.Tag.Get("title")
		property.Description = field.Tag.Get("remark")
		properties[name] = *property

		if isRequiredBinding(field) {
			addRequired(name)
		}
	}

	return &spec.Schema{
		SchemaProps: spec.SchemaProps{
			Type:       []string{"object"},
			Properties: properties,
			Required:   required,
		},
	}
}

func schemaOfType(typeName string) *spec.Schema {
	return &spec.Schema{SchemaProps: spec.SchemaProps{Type: []string{typeName}}}
}

func implementsJSONMarshaler(tpe reflect.Type) bool {
	return tpe.Implements(jsonMarshalerType) || reflect.PointerTo(tpe).Implements(jsonMarshalerType)
}

func implementsTextMarshaler(tpe reflect.Type) bool {
	return tpe.Implements(textMarshalerType) || reflect.PointerTo(tpe).Implements(textMarshalerType)
}

func isRequiredBinding(field reflect.StructField) bool {
	binding := field.Tag.Get("binding")
	if binding == "" {
		return false
	}
	for _, token := range strings.Split(binding, ",") {
		token = strings.TrimSpace(token)
		if token == "required" || strings.HasPrefix(token, "required_") {
			return true
		}
	}
	return false
}

func buildApiPaths(requestApis []*wrapper.RequestApi) *spec.Paths {
	paths := map[string]spec.PathItem{}

	for _, api := range requestApis {
		if api == nil {
			continue
		}
		url := buildApiUrl(api.BasePath, api.RelativePath)

		parameters := buildPathParameters(url)
		if api.RequestObject != nil {
			tpe := reflect.TypeOf(api.RequestObject)
			if isBodyMethod(api.Method) {
				parameters = append(parameters, buildBodyParameters(tpe)...)
			} else {
				parameters = append(parameters, buildQueryParameters(tpe)...)
			}
		}

		operation := &spec.Operation{
			OperationProps: spec.OperationProps{
				Summary:     api.Remark,
				Description: api.Remark,
				Consumes:    []string{exportContentTypeJSON},
				Produces:    []string{exportContentTypeJSON},
				Parameters:  parameters,
				Responses:   buildResponses(api),
			},
		}

		item := paths[url]
		if !assignOperation(&item, api.Method, operation) {
			continue
		}
		paths[url] = item
	}

	return &spec.Paths{
		Paths: paths,
	}
}

func buildApiUrl(basePath, relativePath string) string {
	url := strings.TrimSuffix(strings.TrimSpace(basePath), "/")
	relativePath = strings.TrimSpace(relativePath)
	if relativePath != "" {
		if !strings.HasPrefix(relativePath, "/") {
			url += "/"
		}
		url += relativePath
	}
	for strings.Contains(url, "//") {
		url = strings.ReplaceAll(url, "//", "/")
	}
	if url == "" {
		url = "/"
	} else if !strings.HasPrefix(url, "/") {
		url = "/" + url
	}
	return ginPathParamRe.ReplaceAllString(url, "{$1}")
}

func buildPathParameters(url string) []spec.Parameter {
	var parameters []spec.Parameter
	seen := make(map[string]bool)
	for _, match := range openApiParamRe.FindAllStringSubmatch(url, -1) {
		name := match[1]
		if seen[name] {
			continue
		}
		seen[name] = true
		p := *spec.PathParam(name)
		p.Type = "string"
		parameters = append(parameters, p)
	}
	return parameters
}

func buildQueryParameters(tpe reflect.Type) []spec.Parameter {
	rootSchema := buildSchema(tpe, defaultSchemaDepth, tagFormFirst, map[reflect.Type]bool{})
	if rootSchema == nil || len(rootSchema.Properties) == 0 {
		return nil
	}

	required := make(map[string]bool, len(rootSchema.Required))
	for _, name := range rootSchema.Required {
		required[name] = true
	}

	names := make([]string, 0, len(rootSchema.Properties))
	for name := range rootSchema.Properties {
		names = append(names, name)
	}
	sort.Strings(names)

	parameters := make([]spec.Parameter, 0, len(names))
	for _, name := range names {
		prop := rootSchema.Properties[name]
		if len(prop.Type) == 0 {
			continue
		}
		typeStr := prop.Type[0]
		if typeStr == "" || typeStr == "object" {
			continue // any / 自定义序列化类型与嵌套对象均无法作为 query 参数表达或绑定
		}

		var items *spec.Items
		if typeStr == "array" {
			if prop.Items == nil || prop.Items.Schema == nil || len(prop.Items.Schema.Type) == 0 {
				continue
			}
			itemType := prop.Items.Schema.Type[0]
			if itemType == "" || itemType == "object" || itemType == "array" {
				continue // 结构体数组无法通过 query 绑定，跳过
			}
			items = &spec.Items{SimpleSchema: spec.SimpleSchema{Type: itemType, Format: prop.Items.Schema.Format}}
		}

		p := *spec.QueryParam(name)
		p.Type = typeStr
		p.Format = prop.Format
		p.Description = prop.Description
		p.Required = required[name]
		if items != nil {
			p.Items = items
			p.CollectionFormat = "multi"
		}
		parameters = append(parameters, p)
	}
	return parameters
}

func buildBodyParameters(tpe reflect.Type) []spec.Parameter {
	schema := buildSchema(tpe, defaultSchemaDepth, tagJsonOnly, map[reflect.Type]bool{})
	if schema == nil {
		return nil
	}
	bodyParam := *spec.BodyParam("body", schema)
	bodyParam.Required = true
	return []spec.Parameter{bodyParam}
}

func assignOperation(item *spec.PathItem, method string, operation *spec.Operation) bool {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case http.MethodGet:
		item.Get = operation
	case http.MethodPost:
		item.Post = operation
	case http.MethodPut:
		item.Put = operation
	case http.MethodDelete:
		item.Delete = operation
	case http.MethodPatch:
		item.Patch = operation
	case http.MethodHead:
		item.Head = operation
	case http.MethodOptions:
		item.Options = operation
	default:
		return false // 不支持的 HTTP 方法直接忽略，避免错误塞进 Post
	}
	return true
}

func isBodyMethod(method string) bool {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
		return true
	}
	return false
}

func buildResponses(api *wrapper.RequestApi) *spec.Responses {
	return &spec.Responses{
		ResponsesProps: spec.ResponsesProps{
			StatusCodeResponses: map[int]spec.Response{
				http.StatusOK: {
					ResponseProps: spec.ResponseProps{
						Description: "成功",
						Schema:      CreateSchemaForObject(api.ResponseObject),
					},
				},
			},
		},
	}
}

// fieldTags 按优先级返回参与字段名解析的 tag 列表。
func fieldTags(priority tagPriority) []string {
	if priority == tagJsonOnly {
		return []string{"json"}
	}
	return []string{"form", "json"}
}

// embeddedFieldTagState 检查匿名嵌入字段的 tag 状态：
// skip 为 true 表示 tag 为 "-"（整体排除）；tagged 为 true 表示带命名 tag（按普通字段处理）。
func embeddedFieldTagState(field reflect.StructField, priority tagPriority) (tagged, skip bool) {
	for _, tag := range fieldTags(priority) {
		value := field.Tag.Get(tag)
		if value == "" {
			continue
		}
		parts := strings.Split(value, ",")
		if parts[0] == "-" {
			if len(parts) == 1 {
				return false, true // "-" 表示整体排除
			}
			return true, false // json:"-," 表示字段名为 "-"，按普通字段处理
		}
		if parts[0] != "" {
			return true, false
		}
	}
	return false, false
}

// fieldName 按当前绑定方式的 tag 优先级解析字段名，无 tag 时回落到字段名（首字母小写）；
// 返回空字符串表示该字段应被忽略（与 encoding/json 的 "-" 语义一致）。
func fieldName(field reflect.StructField, priority tagPriority) string {
	for _, tag := range fieldTags(priority) {
		value := field.Tag.Get(tag)
		if value == "" {
			continue
		}
		parts := strings.Split(value, ",")
		if parts[0] == "-" {
			if len(parts) == 1 {
				return ""
			}
			return "-" // json:"-," 表示字段名为 "-"
		}
		if parts[0] != "" {
			return parts[0]
		}
	}
	if len(field.Name) == 1 {
		return strings.ToLower(field.Name)
	}
	return strings.ToLower(field.Name[:1]) + field.Name[1:]
}
