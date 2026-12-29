package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

// ── MCP server (Model Context Protocol, Streamable HTTP transport) ───────────
//
// A minimal, stateless MCP server at /mcp so AI assistants (Claude Code,
// Claude Desktop, Cursor, …) can list, read, tail and search logs.
// Every POST carries one JSON-RPC message and gets one JSON response; no SSE
// stream or session is needed because all tools are simple request/response.
//
// Auth is shared with /api/*: Authorization: Bearer <API_TOKEN>.

const mcpLatestProtocol = "2025-06-18"

var mcpSupportedProtocols = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

var appVersion = "dev" // overridable at build time: -ldflags "-X main.appVersion=v1.2.3"

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// ── Tool definitions ─────────────────────────────────────────────────────────

type mcpTool struct {
	Name        string         `json:"name"`
	Title       string         `json:"title,omitempty"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitempty"`
}

func prop(typ, desc string) map[string]any { return map[string]any{"type": typ, "description": desc} }

var readOnlyAnnotations = map[string]any{"readOnlyHint": true, "openWorldHint": false}

var mcpTools = []mcpTool{
	{
		Name:  "list_logs",
		Title: "List log files",
		Description: "List files and folders in the log directory. Top-level folders are usually one per service. " +
			"Paths are relative to the logs root (use \"\" for the root). Entries like \"web-01:\" at the root are other servers: " +
			"list or search them with a path such as \"web-01:/nginx\"; recursive listings and searches of the root cover only this server. Set recursive=true to get every file in the subtree. " +
			"Set time_range=true to also get each file's first/last log timestamp — use it to find which (possibly rotated, " +
			"e.g. app.log.1 or app.log.2.gz) file covers a period.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":       prop("string", "Folder to list, relative to the logs root, e.g. \"api\". Default: root."),
				"recursive":  prop("boolean", "List all files in the subtree instead of one level. Default false."),
				"time_range": prop("boolean", "Include first_time/last_time of each file's log entries. Default false."),
			},
		},
		Annotations: readOnlyAnnotations,
	},
	{
		Name:  "read_log",
		Title: "Read or tail a log file",
		Description: fmt.Sprintf("Read lines from a log file (plain or .gz). Three ways:\n"+
			"- tail=N: the most recent N lines (\"what just happened\").\n"+
			"- from/to: entries in a time window, e.g. this morning: from=\"06:00\", to=\"12:00\" (times without a date mean today, "+
			"in the server timezone). Jumps straight to the time even in huge files; lines without a timestamp (stack traces) "+
			"stay with their entry. Combine with tail=N for the last N lines of the window.\n"+
			"- offset/limit: page by 1-based line number.\n"+
			"At most %d lines per call. If has_more=true, call again with cursor=next_cursor (and the same from/to) to continue.", maxReadLines),
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":   prop("string", "File path relative to the logs root, e.g. \"api/app.log\"."),
				"tail":   prop("integer", "Return the last N lines. Takes precedence over offset/limit."),
				"offset": prop("integer", "1-based line number to start at. Default 1."),
				"limit":  prop("integer", fmt.Sprintf("Number of lines to return. Default %d, max %d.", defaultReadLines, maxReadLines)),
				"from":   prop("string", "Start of time window (inclusive): \"06:00\", \"2026-12-10 06:00\", RFC3339, \"today\", \"yesterday\", \"-2h\", \"30m ago\"."),
				"to":     prop("string", "End of time window (exclusive), same formats as from."),
				"cursor": prop("integer", "Continue from a previous call's next_cursor."),
			},
			"required": []string{"path"},
		},
		Annotations: readOnlyAnnotations,
	},
	{
		Name:  "search_logs",
		Title: "Search logs",
		Description: "Search one log file or every file under a folder for a keyword or regular expression (Go RE2 syntax), " +
			"like grep. Returns matching lines with file path and line number, optionally with surrounding context lines. " +
			"Case-insensitive by default. Use from/to to only search a time window (e.g. errors this morning: query=\"error\", from=\"06:00\", to=\"12:00\"); " +
			"in folder searches, files with no timestamps or last modified before from are skipped. " +
			"If files_unreadable is set, some files could not be read, so no matches does not mean no errors.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":          prop("string", "Text or regex to search for, e.g. \"ERROR\" or \"timeout|refused\"."),
				"path":           prop("string", "File or folder to search, relative to the logs root. Default: everything."),
				"regex":          prop("boolean", "Treat query as a regular expression. Default false."),
				"case_sensitive": prop("boolean", "Match case exactly. Default false."),
				"context":        prop("integer", fmt.Sprintf("Lines of context before and after each match (0-%d). Default 0.", maxContextLines)),
				"limit":          prop("integer", fmt.Sprintf("Maximum matches to return. Default %d, max %d.", defaultMatches, maxSearchMatches)),
				"file_glob":      prop("string", "Only search files whose name matches this glob, e.g. \"*.log\"."),
				"from":           prop("string", "Only entries at/after this time: \"06:00\", \"2026-12-10 06:00\", RFC3339, \"today\", \"-2h\"."),
				"to":             prop("string", "Only entries before this time, same formats as from."),
			},
			"required": []string{"query"},
		},
		Annotations: readOnlyAnnotations,
	},
}

// ── HTTP handler ─────────────────────────────────────────────────────────────

func mcpHandler(w http.ResponseWriter, r *http.Request) {
	// Stateless server: no server-initiated SSE stream (GET) and no sessions (DELETE).
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "read error"}})
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil || req.JSONRPC != "2.0" || req.Method == "" {
		writeRPC(w, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32600, "invalid JSON-RPC request"}})
		return
	}

	// Notifications (no id) and client responses get 202 with no body.
	if len(req.ID) == 0 || string(req.ID) == "null" {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	result, rerr := mcpDispatch(r.Context(), req)
	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	if rerr != nil {
		resp.Error = rerr
	} else {
		resp.Result = result
	}
	writeRPC(w, resp)
}

func writeRPC(w http.ResponseWriter, resp rpcResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(resp)
}

func mcpDispatch(ctx context.Context, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		version := mcpLatestProtocol
		if slices.Contains(mcpSupportedProtocols, p.ProtocolVersion) {
			version = p.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "logvault", "title": "LogVault", "version": appVersion},
			"instructions": "LogVault gives read-only access to server log files (plain and .gz). Start with list_logs to see the " +
				"available services, use search_logs to find errors or keywords across files, and read_log " +
				"(tail=N) to see the latest lines of a file. For a period like \"this morning\" or \"between 2 and 3pm\", " +
				"pass from/to to read_log or search_logs instead of tailing; if a file has no entries in the window, " +
				"list_logs with time_range=true shows which rotated file covers it. All paths are relative to the logs root. " +
				"Server timezone (used for times without a zone): " + time.Now().Format("MST -07:00") + ".",
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": mcpTools}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcError{-32602, "invalid params"}
		}
		return mcpCallTool(ctx, p.Name, p.Arguments)
	default:
		return nil, &rpcError{-32601, "method not found: " + req.Method}
	}
}

// mcpCallTool runs a tool. Tool failures are reported in-band (isError) so the
// model can see and react to them, per the MCP spec.
func mcpCallTool(ctx context.Context, name string, raw json.RawMessage) (any, *rpcError) {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	var (
		out any
		err error
	)
	switch name {
	case "list_logs":
		var a struct {
			Path      string `json:"path"`
			Recursive bool   `json:"recursive"`
			TimeRange bool   `json:"time_range"`
		}
		if err = json.Unmarshal(raw, &a); err == nil {
			out, err = listLogs(ctx, a.Path, a.Recursive, a.TimeRange)
		}
	case "read_log":
		var a struct {
			Path   string `json:"path"`
			Offset int    `json:"offset"`
			Limit  int    `json:"limit"`
			Tail   int    `json:"tail"`
			From   string `json:"from"`
			To     string `json:"to"`
			Cursor int64  `json:"cursor"`
		}
		if err = json.Unmarshal(raw, &a); err == nil {
			if a.Path == "" {
				err = fmt.Errorf("path is required")
			} else {
				out, err = readLog(ctx, a.Path, ReadOptions{
					Offset: a.Offset, Limit: a.Limit, Tail: a.Tail, From: a.From, To: a.To, Cursor: a.Cursor,
				})
			}
		}
	case "search_logs":
		var a struct {
			Query         string `json:"query"`
			Path          string `json:"path"`
			Regex         bool   `json:"regex"`
			CaseSensitive bool   `json:"case_sensitive"`
			Context       int    `json:"context"`
			Limit         int    `json:"limit"`
			FileGlob      string `json:"file_glob"`
			From          string `json:"from"`
			To            string `json:"to"`
		}
		if err = json.Unmarshal(raw, &a); err == nil {
			out, err = searchLogs(ctx, a.Path, SearchOptions{
				Query: a.Query, Regex: a.Regex, CaseSensitive: a.CaseSensitive,
				Context: a.Context, Limit: a.Limit, FileGlob: a.FileGlob,
				From: a.From, To: a.To,
			})
		}
	default:
		return nil, &rpcError{-32602, "unknown tool: " + name}
	}

	if err != nil {
		return map[string]any{
			"content": []map[string]any{{"type": "text", "text": "Error: " + err.Error()}},
			"isError": true,
		}, nil
	}
	var text strings.Builder
	enc := json.NewEncoder(&text)
	enc.SetEscapeHTML(false) // keeps XML and HTML logs small and readable
	enc.Encode(out)
	return map[string]any{
		"content":           []map[string]any{{"type": "text", "text": strings.TrimSpace(text.String())}},
		"structuredContent": out,
	}, nil
}
