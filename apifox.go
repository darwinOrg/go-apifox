package apifox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/darwinOrg/go-web/swagger"
	"github.com/darwinOrg/go-web/wrapper"
	"github.com/subosito/gotenv"
)

const (
	apifoxVersionHeader = "X-Apifox-Version"
	apifoxVersionValue  = "2024-01-20"
	apifoxLocaleQuery   = "locale=zh-CN"

	importDataPath     = "/api/v1/projects/%s/import-data?" + apifoxLocaleQuery
	createFolderPath   = "/api/v1/projects/%s/api-folders?" + apifoxLocaleQuery
	detailFoldersPath  = "/api/v1/projects/%s/api-detail-folders?" + apifoxLocaleQuery
	contentTypeJSON    = "application/json; charset=utf-8"
	contentTypeForm    = "application/x-www-form-urlencoded; charset=utf-8"
	apifoxTimeout      = 5 * time.Minute
	defaultApifoxBase  = "https://api.apifox.com"
	rootFolderParentId = "0"
)

var (
	apifoxHttpClient = &http.Client{Timeout: apifoxTimeout}
	// apifoxBaseUrl 抽成变量便于测试替换，默认指向 Apifox 公有云。
	apifoxBaseUrl = defaultApifoxBase
)

type SyncToApifoxRequest struct {
	Title               string
	Description         string
	Version             string
	ProjectId           string              // 项目 ID，打开 Apifox 进入项目里的“项目设置”查看
	AccessToken         string              // 身份认证，如果只是同步接口到根目录，使用个人令牌即可，否则可从网页版apifox登录后，从某个XHR接口的Authorization请求头获取Bearer后的token
	ApiOverwriteMode    ApiOverwriteMode    // 匹配到相同接口时的覆盖模式，不传表示忽略
	SchemaOverwriteMode SchemaOverwriteMode // 匹配到相同数据模型时的覆盖模式，不传表示忽略
	SyncApiFolder       bool                // 是否同步更新接口所在目录
	ImportBasePath      bool                // 是否在接口路径加上basePath，建议不传，即为false，推荐将BasePath放到环境里的“前置URL”里
	ApiFolderPath       string              // 导入的目标目录路径，多级目录用“/”分割，若目录不存在则自动创建
	BaseUrl             string              // 可选，Apifox 服务地址，默认 https://api.apifox.com
}

type apifoxImportDataBody struct {
	ImportFormat        string              `json:"importFormat"`
	Data                string              `json:"data"`
	ApiOverwriteMode    ApiOverwriteMode    `json:"apiOverwriteMode"`
	SchemaOverwriteMode SchemaOverwriteMode `json:"schemaOverwriteMode"`
	SyncApiFolder       bool                `json:"syncApiFolder"`
	ApiFolderId         string              `json:"apiFolderId,omitempty"`
	ImportBasePath      bool                `json:"importBasePath"`
}

type apifoxResult[T any] struct {
	Success bool   `json:"success"`
	Data    T      `json:"data"`
	Message string `json:"message"`
}

type apifoxCreateDirData struct {
	Id int64 `json:"id"`
}

type apifoxDetailFoldersData struct {
	Id       int64  `json:"id"`
	Name     string `json:"name"`
	ParentId string `json:"parentId"`
}

type ApiOverwriteMode string

const (
	ApiOverwriteModeMethodAndPath ApiOverwriteMode = "methodAndPath"
	ApiOverwriteModeBoth          ApiOverwriteMode = "both"
	ApiOverwriteModeMerge         ApiOverwriteMode = "merge"
	ApiOverwriteModeIgnore        ApiOverwriteMode = "ignore"
)

type SchemaOverwriteMode string

const (
	SchemaOverwriteModeName   SchemaOverwriteMode = "name"
	SchemaOverwriteModeBoth   SchemaOverwriteMode = "both"
	SchemaOverwriteModeMerge  SchemaOverwriteMode = "merge"
	SchemaOverwriteModeIgnore SchemaOverwriteMode = "ignore"
)

type syncToApifoxOptions struct {
	projectId           string
	accessToken         string
	apiOverwriteMode    ApiOverwriteMode
	schemaOverwriteMode SchemaOverwriteMode
	baseUrl             string
}

func (m ApiOverwriteMode) valid() bool {
	switch m {
	case ApiOverwriteModeMethodAndPath, ApiOverwriteModeBoth, ApiOverwriteModeMerge, ApiOverwriteModeIgnore:
		return true
	}
	return false
}

func (m SchemaOverwriteMode) valid() bool {
	switch m {
	case SchemaOverwriteModeName, SchemaOverwriteModeBoth, SchemaOverwriteModeMerge, SchemaOverwriteModeIgnore:
		return true
	}
	return false
}

func (r *SyncToApifoxRequest) validate() (*syncToApifoxOptions, error) {
	if r == nil {
		return nil, errors.New("同步请求不能为空")
	}

	projectId := strings.TrimSpace(r.ProjectId)
	if projectId == "" {
		return nil, errors.New("ProjectId 不能为空")
	}

	accessToken := strings.TrimSpace(r.AccessToken)
	if accessToken == "" {
		return nil, errors.New("AccessToken 不能为空")
	}

	apiOverwriteMode := r.ApiOverwriteMode
	if apiOverwriteMode == "" {
		apiOverwriteMode = ApiOverwriteModeIgnore
	}
	if !apiOverwriteMode.valid() {
		return nil, fmt.Errorf("不支持的 ApiOverwriteMode: %s", apiOverwriteMode)
	}

	schemaOverwriteMode := r.SchemaOverwriteMode
	if schemaOverwriteMode == "" {
		schemaOverwriteMode = SchemaOverwriteModeIgnore
	}
	if !schemaOverwriteMode.valid() {
		return nil, fmt.Errorf("不支持的 SchemaOverwriteMode: %s", schemaOverwriteMode)
	}

	baseUrl := strings.TrimRight(strings.TrimSpace(r.BaseUrl), "/")
	if baseUrl == "" {
		baseUrl = strings.TrimRight(apifoxBaseUrl, "/")
	}
	if baseUrl == "" {
		baseUrl = defaultApifoxBase
	}

	return &syncToApifoxOptions{
		projectId:           projectId,
		accessToken:         accessToken,
		apiOverwriteMode:    apiOverwriteMode,
		schemaOverwriteMode: schemaOverwriteMode,
		baseUrl:             baseUrl,
	}, nil
}

func SyncRequestApisToApifox(req *SyncToApifoxRequest, requestApis []*wrapper.RequestApi) error {
	if req == nil {
		return errors.New("同步请求不能为空")
	}
	if len(requestApis) == 0 {
		log.Print("没有需要导出的接口定义")
		return nil
	}

	swaggerProps := swagger.BuildSwaggerProps(&swagger.ExportSwaggerRequest{
		Title:       req.Title,
		Description: req.Description,
		Version:     req.Version,
		RequestApis: requestApis,
	})
	swaggerJsonBytes, err := json.MarshalIndent(swaggerProps, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化 swagger 文档失败: %w", err)
	}

	return SyncSwaggerJsonBytesToApifox(req, swaggerJsonBytes)
}

func SyncRequestApisToApifoxDefault(apifoxFolder string) error {
	loadDotEnv()

	projectId := strings.TrimSpace(os.Getenv("APIFOX_PROJECT_ID"))
	accessToken := strings.TrimSpace(os.Getenv("APIFOX_ACCESS_TOKEN"))
	if projectId == "" || accessToken == "" {
		return errors.New("未配置环境变量 APIFOX_PROJECT_ID 或 APIFOX_ACCESS_TOKEN")
	}

	return SyncRequestApisToApifox(&SyncToApifoxRequest{
		ProjectId:           projectId,
		AccessToken:         accessToken,
		ApiOverwriteMode:    ApiOverwriteModeMethodAndPath,
		SchemaOverwriteMode: SchemaOverwriteModeBoth,
		ApiFolderPath:       apifoxFolder,
	}, wrapper.RequestApis)
}

func SyncSwaggerJsonFileToApifox(req *SyncToApifoxRequest, swaggerJsonFile string) error {
	if req == nil {
		return errors.New("同步请求不能为空")
	}

	swaggerJsonBytes, err := os.ReadFile(swaggerJsonFile)
	if err != nil {
		return fmt.Errorf("读取 swagger 文件[%s]失败: %w", swaggerJsonFile, err)
	}

	return SyncSwaggerJsonBytesToApifox(req, swaggerJsonBytes)
}

func SyncSwaggerJsonBytesToApifox(req *SyncToApifoxRequest, swaggerJsonBytes []byte) error {
	opts, err := req.validate()
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(swaggerJsonBytes)) == 0 {
		return errors.New("swagger json 内容不能为空")
	}
	if !json.Valid(swaggerJsonBytes) {
		return errors.New("swagger json 内容不是合法的 JSON")
	}

	headers := apifoxHeaders(opts.accessToken)

	var apiFolderId string
	if folderNames := splitApiFolderPath(req.ApiFolderPath); len(folderNames) > 0 {
		folderId, err := ensureApiFolder(opts.baseUrl, opts.projectId, headers, folderNames)
		if err != nil {
			return err
		}
		if folderId > 0 {
			apiFolderId = strconv.FormatInt(folderId, 10)
		}
	}

	importDataBody := apifoxImportDataBody{
		ImportFormat:        "openapi",
		Data:                string(swaggerJsonBytes),
		ApiOverwriteMode:    opts.apiOverwriteMode,
		SchemaOverwriteMode: opts.schemaOverwriteMode,
		SyncApiFolder:       req.SyncApiFolder,
		ApiFolderId:         apiFolderId,
		ImportBasePath:      req.ImportBasePath,
	}
	importDataBytes, err := json.Marshal(importDataBody)
	if err != nil {
		return fmt.Errorf("序列化 apifox 导入请求失败: %w", err)
	}

	importDataUrl := fmt.Sprintf("%s"+importDataPath, opts.baseUrl, url.PathEscape(opts.projectId))
	respBytes, err := doApifoxRequest(http.MethodPost, importDataUrl, headers, importDataBytes, contentTypeJSON)
	if err != nil {
		return fmt.Errorf("导入 apifox 接口失败: %w", err)
	}

	result, err := decodeApifoxResult[json.RawMessage](respBytes)
	if err != nil {
		return err
	}
	return checkApifoxResult(result, "导入 apifox 接口", respBytes)
}

func ensureApiFolder(baseUrl, projectId string, headers map[string]string, folderNames []string) (int64, error) {
	detailFoldersUrl := fmt.Sprintf("%s"+detailFoldersPath, baseUrl, url.PathEscape(projectId))
	detailFoldersRespBytes, err := doApifoxRequest(http.MethodGet, detailFoldersUrl, headers, nil, "")
	if err != nil {
		return 0, fmt.Errorf("获取 apifox 目录列表失败: %w", err)
	}
	detailFoldersResp, err := decodeApifoxResult[[]*apifoxDetailFoldersData](detailFoldersRespBytes)
	if err != nil {
		return 0, err
	}
	if err = checkApifoxResult(detailFoldersResp, "获取 apifox 目录列表", detailFoldersRespBytes); err != nil {
		return 0, err
	}
	folders := detailFoldersResp.Data

	parentId := rootFolderParentId
	var apiFolderId int64
	for _, folderName := range folderNames {
		if folderId, found := findFolderId(folders, folderName, parentId); found {
			apiFolderId = folderId
			parentId = strconv.FormatInt(folderId, 10)
			continue
		}

		form := url.Values{}
		form.Set("name", folderName)
		form.Set("parentId", parentId)
		createFolderUrl := fmt.Sprintf("%s"+createFolderPath, baseUrl, url.PathEscape(projectId))
		createFolderRespBytes, err := doApifoxRequest(http.MethodPost, createFolderUrl, headers, []byte(form.Encode()), contentTypeForm)
		if err != nil {
			return 0, fmt.Errorf("创建 apifox 目录[%s]失败: %w", folderName, err)
		}
		createFolderResp, err := decodeApifoxResult[apifoxCreateDirData](createFolderRespBytes)
		if err != nil {
			return 0, err
		}
		if err = checkApifoxResult(createFolderResp, fmt.Sprintf("创建 apifox 目录[%s]", folderName), createFolderRespBytes); err != nil {
			return 0, err
		}
		if createFolderResp.Data.Id <= 0 {
			return 0, fmt.Errorf("创建 apifox 目录[%s]失败: 未返回有效的目录 ID", folderName)
		}

		apiFolderId = createFolderResp.Data.Id
		parentId = strconv.FormatInt(apiFolderId, 10)
	}

	return apiFolderId, nil
}

func findFolderId(folders []*apifoxDetailFoldersData, name, parentId string) (int64, bool) {
	for _, folder := range folders {
		if folder == nil || folder.Name != name {
			continue
		}
		if normalizeParentId(folder.ParentId) != parentId {
			continue
		}
		return folder.Id, true
	}
	return 0, false
}

func normalizeParentId(parentId string) string {
	value := strings.TrimSpace(parentId)
	if value == "" || value == rootFolderParentId {
		return rootFolderParentId
	}
	return value
}

func splitApiFolderPath(apiFolderPath string) []string {
	apiFolderPath = strings.ReplaceAll(apiFolderPath, "\\", "/")
	parts := strings.Split(apiFolderPath, "/")
	folderNames := make([]string, 0, len(parts))
	for _, part := range parts {
		if name := strings.TrimSpace(part); name != "" {
			folderNames = append(folderNames, name)
		}
	}
	return folderNames
}

func apifoxHeaders(accessToken string) map[string]string {
	return map[string]string{
		apifoxVersionHeader: apifoxVersionValue,
		"Authorization":     "Bearer " + accessToken,
	}
}

func doApifoxRequest(method, requestUrl string, headers map[string]string, body []byte, contentType string) ([]byte, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}

	request, err := http.NewRequest(method, requestUrl, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("构建 apifox 请求失败: %w", err)
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}

	response, err := apifoxHttpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("请求 apifox 失败: %w", err)
	}
	defer func() {
		_ = response.Body.Close()
	}()

	responseBytes, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("读取 apifox 响应失败: %w", err)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("apifox 返回异常状态码 %d, 响应: %s", response.StatusCode, responseSnippet(responseBytes))
	}
	return responseBytes, nil
}

func decodeApifoxResult[T any](body []byte) (*apifoxResult[T], error) {
	var result apifoxResult[T]
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("解析 apifox 响应失败: %w, 响应: %s", err, responseSnippet(body))
	}
	return &result, nil
}

func checkApifoxResult[T any](result *apifoxResult[T], action string, body []byte) error {
	if result.Success {
		return nil
	}
	if message := strings.TrimSpace(result.Message); message != "" {
		return fmt.Errorf("%s失败: %s", action, message)
	}
	return fmt.Errorf("%s失败, 响应: %s", action, responseSnippet(body))
}

func responseSnippet(body []byte) string {
	const maxRunes = 256
	text := strings.TrimSpace(string(body))
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	return string(runes[:maxRunes]) + "..."
}

func loadDotEnv() {
	confRoot := strings.TrimSpace(os.Getenv("CONF_ROOT"))
	if confRoot == "" {
		confRoot = "resources"
	}
	dir := findDirUpward(confRoot)
	if dir == "" {
		return
	}
	_ = gotenv.Load(filepath.Join(dir, ".env"))
}

func findDirUpward(dir string) string {
	if filepath.IsAbs(dir) {
		if isDir(dir) {
			return dir
		}
		return ""
	}

	currentDir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		candidate := filepath.Join(currentDir, dir)
		if isDir(candidate) {
			return candidate
		}

		parentDir := filepath.Dir(currentDir)
		if parentDir == currentDir {
			return ""
		}
		currentDir = parentDir
	}
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
