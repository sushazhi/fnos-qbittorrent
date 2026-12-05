package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// supportedProtocolVersions 是服务端认的 MCP 协议版本；客户端给其他值时
// 回落到最早的 2025-03-26（与 Python 版一致，便于旧客户端继续工作）。
var supportedProtocolVersions = map[string]bool{
	"2025-03-26": true,
	"2025-06-18": true,
}

func itoa(n int) string { return strconv.Itoa(n) }

// rpcResult 构造成功响应；id 原样回显（可能是字符串、数字或 null）。
func rpcResult(id json.RawMessage, res any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "result": res}
}

// rpcErrorObject 构造错误响应。
func rpcErrorObject(id json.RawMessage, code int, message string) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": message},
	}
}

// rpcError 直接把错误写回 HTTP 层（id 为 null）。
func (s *Server) rpcError(w http.ResponseWriter, status, code int, message string) {
	s.sendJSON(w, status, rpcErrorObject(nil, code, message))
}

// dispatch 处理单条 JSON-RPC 消息；第二个返回值表示是否需要响应
// （notifications/* 不需要）。
func dispatch(obj map[string]any) (any, bool) {
	method, _ := obj["method"].(string)
	params, _ := obj["params"].(map[string]any)

	id := json.RawMessage("null")
	if v, ok := obj["id"]; ok && v != nil {
		if b, err := json.Marshal(v); err == nil {
			id = b
		}
	}

	switch {
	case method == "initialize":
		clientVer, _ := params["protocolVersion"].(string)
		proto := "2025-03-26"
		if supportedProtocolVersions[clientVer] {
			proto = clientVer
		}
		return rpcResult(id, map[string]any{
			"protocolVersion": proto,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": serverName, "version": serverVersion},
		}), true

	case strings.HasPrefix(method, "notifications/"):
		return nil, false

	case method == "ping":
		return rpcResult(id, map[string]any{}), true

	case method == "tools/list":
		return rpcResult(id, map[string]any{"tools": buildToolsSchema()}), true

	case method == "tools/call":
		return callTool(id, params), true

	default:
		return rpcErrorObject(id, -32601, "Method not found: "+method), true
	}
}

// callTool 执行工具调用，按 MCP 规范把结果包成 content + isError。
//
// 高危工具被管理员禁用时，即使参数合法也直接返回错误结果（而不是 -32602），
// 这样 AI 客户端能拿到可读原因并提示用户去开开关。
func callTool(id json.RawMessage, params map[string]any) any {
	name, _ := params["name"].(string)
	def, ok := toolsByName[name]
	if !ok {
		return rpcErrorObject(id, -32602, "未知工具: "+name)
	}
	if def.dangerous && !allowDangerous {
		return rpcResult(id, map[string]any{
			"content": []any{map[string]any{
				"type": "text",
				"text": fmt.Sprintf("该操作属于高危操作（%s），当前已被管理员禁用。"+
					"请在 qBittorrent 应用标题栏「MCP 服务设置」中开启「允许高危操作」后重试。", name),
			}},
			"isError": true,
		})
	}

	args, _ := params["arguments"].(map[string]any)
	if args == nil {
		args = map[string]any{}
	}
	text, isErr := safeCall(def.impl, args)
	return rpcResult(id, map[string]any{
		"content": []any{map[string]any{"type": "text", "text": text}},
		"isError": isErr,
	})
}

// safeCall 兜住工具实现的 panic：任何一个工具的 bug 都不该把整个 MCP 服务带崩。
func safeCall(fn func(map[string]any) (string, bool), args map[string]any) (text string, isErr bool) {
	defer func() {
		if r := recover(); r != nil {
			text = fmt.Sprintf("工具执行异常: %v", r)
			isErr = true
		}
	}()
	return fn(args)
}

// buildToolsSchema 构建 tools/list 返回值：高危工具被禁用时在描述里标注，
// 并用 annotations.readOnlyHint 告诉客户端是否只读。
func buildToolsSchema() []any {
	schema := make([]any, 0, len(toolDefs))
	for _, t := range toolDefs {
		desc := t.description
		if t.dangerous && !allowDangerous {
			desc += "（注意：该工具已被管理员禁用，调用会返回错误）"
		}
		schema = append(schema, map[string]any{
			"name":        t.name,
			"description": desc,
			"inputSchema": t.inputSchema,
			"annotations": map[string]any{"readOnlyHint": !t.dangerous},
		})
	}
	return schema
}
