package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// trimCallTimeout 与 Python 版一致：本地 Unix socket 调用 5s 足够，
// 超时就降级，绝不能让 fnOS 后端卡住 WebUI 的主流程。
const trimCallTimeout = 5 * time.Second

// trimMaxRespBytes 给后端响应一个硬上限，防止异常大响应把网关内存吃掉。
const trimMaxRespBytes = 8 << 20

// trimAppURI 的 host 只是占位：DialContext 一律拨到 Unix socket。
const trimAppURI = "http://localhost/api/v1/trimapp"

// TrimClient 通过 fnOS 开放 API 的 Unix socket 调用后端能力
// （路径语义化、目录 ACL 查询、平台配置等）。
type TrimClient struct {
	socketPath string
	client     *http.Client
}

func newTrimClient() *TrimClient {
	// 复用同一个 Transport 让连接与缓冲区有界；DisableKeepAlives 是因为
	// 这个 socket 调用频率很低（多数结果还有缓存），没必要维护空闲连接。
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			d := net.Dialer{Timeout: trimCallTimeout}
			return d.DialContext(ctx, "unix", trimSocketPath)
		},
		DisableKeepAlives: true,
	}
	return &TrimClient{
		socketPath: trimSocketPath,
		client:     &http.Client{Transport: tr, Timeout: trimCallTimeout},
	}
}

// Call 调用一个开放 API 请求名，成功（响应 code==0）时返回 data 的原始 JSON。
//
// 任何失败都返回 error 由调用方降级：语义路径/ACL/系统语言都属于增强信息，
// 后端不可用时（旧系统、无 token、socket 不存在）不能让接口整体失败。
func (c *TrimClient) Call(req string, data any) (json.RawMessage, error) {
	token := strings.TrimSpace(os.Getenv("TRIM_API_TOKEN"))
	if token == "" {
		// 与 Python 一致：没有 token 直接返回失败，不发无意义的请求
		return nil, errors.New("TRIM_API_TOKEN 未设置")
	}
	if data == nil {
		data = map[string]any{}
	}
	payload, err := json.Marshal(map[string]any{
		"req": req,
		// appName 必须是 manifest 里的包名：以前写死 "qbittorrent"，包名改成
		// qBittorrent-VueTorrent 之后系统侧会按「非本机应用」拒绝，语义路径/ACL
		// 这些增强信息全部静默降级（表现为路径显示不友好、hasACL 永远 true）。
		"appName": appName,
		"data":    data,
	})
	if err != nil {
		return nil, fmt.Errorf("编码开放 API 请求失败: %w", err)
	}
	httpReq, err := http.NewRequest(http.MethodPost, trimAppURI, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, trimMaxRespBytes))
	if err != nil {
		return nil, err
	}
	// 与 Python 一致：不看 HTTP 状态码，只看信封里的 code——
	// 旧系统可能用 200 之外的码回错误，但仍带可解析的信封。
	var envelope struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("解析开放 API 响应失败: %w", err)
	}
	if envelope.Code != 0 {
		return nil, fmt.Errorf("开放 API %s 返回 code=%d", req, envelope.Code)
	}
	return envelope.Data, nil
}
