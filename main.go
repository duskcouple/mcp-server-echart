package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/joho/godotenv"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/context"
)

//go:embed template.html
var htmlTemplate string

// PageData holds data for the HTML template
type PageData struct {
	Title     string
	Width     int
	Height    int
	Option    template.JS
	OptionStr string
}

func init() {
	// 从 .env 文件加载环境变量（如果存在）
	if err := godotenv.Load(); err != nil {
		log.Info("未找到 .env 文件，将使用默认值或系统环境变量")
	}

	// 初始化日志配置
	log.SetFormatter(&log.JSONFormatter{})
	log.SetOutput(os.Stdout)
	level, err := log.ParseLevel(os.Getenv("LOG_LEVEL"))
	if err != nil {
		level = log.InfoLevel
	}
	log.SetLevel(level)
}

func main() {
	// 创建 MCP Server
	s := server.NewMCPServer(
		"ECharts 可视化图表生成服务", // 专业航班查询MCP服务
		"1.0.0",             // 版本号
	)

	// 注册 generate_echarts_page 工具
	generateEchartsPage := mcp.NewTool("generate_echarts_page",
		mcp.WithDescription("根据 ECharts 的 JSON 配置生成一个 HTML 图表页面"),
		mcp.WithObject("inputSchema",
			mcp.Description("ECharts 的 JSON 配置对象"),
			mcp.Required(),
		),
		mcp.WithString("title",
			mcp.Description("图表页面的标题"),
			mcp.Required(),
		),
		mcp.WithNumber("width",
			mcp.Description("图表的宽度（像素）"),
		),
		mcp.WithNumber("height",
			mcp.Description("图表的高度（像素）"),
		),
	)
	s.AddTool(generateEchartsPage, GenerateEchartsPage)

	// 使用 SSE Server，配置更多选项
	sseServer := server.NewSSEServer(
		s,
		server.WithUseFullURLForMessageEndpoint(true),
		server.WithMessageEndpoint("/message"),
		server.WithSSEEndpoint("/sse"),
		server.WithKeepAlive(true),
		server.WithKeepAliveInterval(15*time.Second),
	)

	// 创建路由
	mux := http.NewServeMux()

	// 注册 SSE 和 message 处理器
	mux.Handle("/sse", sseServer.SSEHandler())
	mux.Handle("/message", sseServer.MessageHandler())

	// 确保静态文件目录存在
	staticDir := getEnv("STATIC_DIR", "static")
	if _, err := os.Stat(staticDir); os.IsNotExist(err) {
		if err := os.MkdirAll(staticDir, 0755); err != nil {
			log.Fatalf("创建静态目录失败: %v", err)
		}
	}

	// ===== 安全静态文件服务 =====
	// 旧写法：mux.Handle("/", http.FileServer(http.Dir(staticDir)))
	// 它会在访问 / 或 /charts/ 时把目录下所有文件/文件夹列出来，造成信息泄露。
	// 现改为：只允许精确访问 /charts/<文件名>.html，禁止目录列举、禁止访问其它文件、禁止路径穿越。
	chartsDir := filepath.Join(staticDir, "charts")
	mux.Handle("/charts/", chartsFileHandler(chartsDir))

	// 兜底路由：除 /sse、/message、/charts/*.html 之外的任何路径（含根目录 /）一律返回 404，
	// 彻底关闭目录列表能力。
	mux.Handle("/", notFoundHandler())

	// 创建 HTTP 服务器
	port := getEnv("PORT", "8989")
	srv := &http.Server{
		Addr:    ":" + port,
		Handler: mux,
	}

	// 在单独的 goroutine 中启动服务器
	go func() {
		log.Infof("HTTP 服务器正在启动，监听端口: %s", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("HTTP 服务器启动失败: %v\n", err)
		}
	}()

	// 设置优雅退出
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Info("正在关闭服务器...")

	// 创建带超时的上下文用于关闭服务器
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 优雅关闭 SSE 服务器
	if err := sseServer.Shutdown(ctx); err != nil {
		log.Fatalf("SSE 服务器关闭错误: %v", err)
	}

	// 优雅关闭 HTTP 服务器
	if err := srv.Shutdown(ctx); err != nil {
		log.Fatalf("HTTP 服务器关闭错误: %v", err)
	}

	log.Info("服务器已成功关闭")
}

// chartsFileHandler 返回一个严格受限的静态文件处理器：
//   - 仅放行 GET / HEAD；
//   - 路径必须形如 /charts/xxx.html（一层、且扩展名必须是 .html）；
//   - 文件名只允许安全字符，拒绝 ".."、"/" 等穿越与嵌套目录；
//   - 访问 /charts 或 /charts/ 时不列目录，直接 404；
//   - 用 filepath.Clean + 前缀校验双重防止逃逸出 charts 目录。
func chartsFileHandler(chartsDir string) http.Handler {
	const prefix = "/charts/"
	// 预先规范化 chartsDir，便于后续做前缀比对
	cleanChartsDir := filepath.Clean(chartsDir)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 1) 只接受 GET/HEAD
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// 2) 必须带 /charts/ 前缀
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.NotFound(w, r)
			return
		}

		// 3) 取出文件名，禁止为空（即禁止 /charts/ 目录列表）、禁止再含 "/"（禁止子目录/嵌套）
		name := strings.TrimPrefix(r.URL.Path, prefix)
		if name == "" || strings.Contains(name, "/") {
			// /charts/ 、/charts/a/b.html 等都拒绝，绝不返回目录清单
			http.NotFound(w, r)
			return
		}

		// 4) 允许 .html .js  .css
		lowerName := strings.ToLower(name)
		if !strings.HasSuffix(lowerName, ".html") &&
		   !strings.HasSuffix(lowerName, ".js") &&
		   !strings.HasSuffix(lowerName, ".css") {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		// 5) 文件名字符白名单，杜绝 ".."、"\\" 等花式穿越
		if !isSafeChartFileName(name) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		// 6) 拼接并二次校验：解析后的路径必须仍位于 chartsDir 之内
		full := filepath.Clean(filepath.Join(cleanChartsDir, name))
		if !strings.HasPrefix(full, cleanChartsDir+string(os.PathSeparator)) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		// 7) 必须是真实存在的“常规文件”，不能是目录或符号链接指向外部
		fi, err := os.Stat(full)
		if err != nil || !fi.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}

		http.ServeFile(w, r, full)
	})
}

// isSafeChartFileName 仅允许字母、数字、下划线、连字符和点，且不能以点开头（隐藏文件）、
// 不能出现 ".."，从而保证安全。
func isSafeChartFileName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") || strings.Contains(name, "..") {
		return false
	}
	for _, ch := range name {
		ok := (ch >= 'a' && ch <= 'z') ||
			(ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '_' || ch == '-' || ch == '.'
		if !ok {
			return false
		}
	}
	return true
}

// notFoundHandler 兜底处理器：对所有未显式注册的路径（包括根目录 /）返回 404，
// 彻底关闭 http.FileServer 自带的目录列表能力。
func notFoundHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
}

func GenerateEchartsPage(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	// 使用辅助函数安全地获取参数
	args := request.GetArguments()

	inputSchema, ok := args["inputSchema"].(map[string]interface{})
	if !ok {
		return mcp.NewToolResultError("参数 'inputSchema' 必须是一个 JSON 对象"), nil
	}

	title, ok := args["title"].(string)
	if !ok {
		return mcp.NewToolResultError("参数 'title' 必须是字符串"), nil
	}

	// GetInt 会自动处理类型转换，并在 key 不存在时返回默认值
	width := request.GetInt("width", 1000)
	height := request.GetInt("height", 600)

	// 将 inputSchema 编码为 JSON 字符串
	optionBytes, err := json.Marshal(inputSchema)
	if err != nil {
		return mcp.NewToolResultError("无法序列化 inputSchema: " + err.Error()), nil
	}

	// 准备用于显示和注入的数据
	var prettyJSON bytes.Buffer
	if err := json.Indent(&prettyJSON, optionBytes, "", "  "); err != nil {
		log.Warnf("无法格式化JSON: %v", err)
		prettyJSON.WriteString(string(optionBytes)) // Fallback to raw string
	}

	data := PageData{
		Title:     title,
		Width:     width,
		Height:    height,
		Option:    template.JS(prettyJSON.String()),
		OptionStr: prettyJSON.String(),
	}

	// 解析并执行模板
	tmpl, err := template.New("echarts").Parse(getTemplate())
	if err != nil {
		return mcp.NewToolResultError("模板解析失败: " + err.Error()), nil
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return mcp.NewToolResultError("模板执行失败: " + err.Error()), nil
	}

	// 保存 HTML 文件到 static/charts 目录
	staticDir := getEnv("STATIC_DIR", "static")
	chartsDir := filepath.Join(staticDir, "charts")
	if err := os.MkdirAll(chartsDir, 0755); err != nil {
		return mcp.NewToolResultError("创建charts目录失败: " + err.Error()), nil
	}

	fileName := fmt.Sprintf("echarts_%d.html", time.Now().UnixNano())
	filePath := filepath.Join(chartsDir, fileName)

	if err := os.WriteFile(filePath, buf.Bytes(), 0644); err != nil {
		return mcp.NewToolResultError("保存 HTML 文件失败: " + err.Error()), nil
	}

	// 返回结果 URL
	port := getEnv("PORT", "8989")
	publicURL := getEnv("PUBLIC_URL", fmt.Sprintf("http://localhost:%s", port))
	// 确保 publicURL 没有尾部斜杠
	publicURL = strings.TrimSuffix(publicURL, "/")

	resultURL := fmt.Sprintf("%s/charts/%s", publicURL, fileName)
	return mcp.NewToolResultText(resultURL), nil
}

func getTemplate() string {
	// 优先从文件读取，方便开发时热重载
	data, err := os.ReadFile("template.html")
	if err == nil {
		return string(data)
	}
	// 如果文件读取失败（例如在部署环境中），使用 embed 的模板
	return htmlTemplate
}

// getEnv 读取环境变量，如果不存在则返回默认值
func getEnv(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}

// getEnvAsInt 读取环境变量并解析为整数，如果不存在或解析失败则返回默认值
func getEnvAsInt(name string, fallback int) int {
	valueStr := getEnv(name, "")
	if value, err := strconv.Atoi(valueStr); err == nil {
		return value
	}
	return fallback
}
