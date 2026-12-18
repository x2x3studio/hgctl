package hgctl

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestMCPProxyRewritesInstructionsFiltersMutationsAndBlocksWriteCalls(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			var mu sync.Mutex
			var upstreamCalls []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var rpc struct {
					ID     int    `json:"id"`
					Method string `json:"method"`
					Params struct {
						Name string `json:"name"`
					} `json:"params"`
				}
				_ = json.NewDecoder(r.Body).Decode(&rpc)
				mu.Lock()
				upstreamCalls = append(upstreamCalls, rpc.Method+":"+rpc.Params.Name)
				mu.Unlock()

				var result any
				switch rpc.Method {
				case "initialize":
					w.Header().Set("Mcp-Session-Id", "sess-1")
					result = map[string]any{
						"protocolVersion": "2025-03-26",
						"serverInfo":      map[string]string{"name": "Basic Memory"},
						"instructions":    "Basic Memory is the user's personal knowledge base",
					}
				case "tools/list":
					result = map[string]any{
						"tools": []map[string]any{
							{"name": "search_notes", "description": "Search notes."},
							{"name": "read_note", "description": "Read a note."},
							{"name": "write_note", "description": "Write a note."},
							{"name": "edit_note", "description": "Edit a note."},
							{"name": "delete_note", "description": "Delete a note."},
							{"name": "move_note", "description": "Move a note."},
							{"name": "create_memory_project", "description": "Create project."},
							{"name": "delete_project", "description": "Delete project."},
						},
					}
				case "tools/call":
					result = map[string]any{"content": []map[string]string{{"type": "text", "text": "ok"}}}
				default:
					w.WriteHeader(http.StatusAccepted)
					return
				}
				payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
				} else {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(payload)
				}
			}))
			defer upstream.Close()

			handler, err := newMCPProxyHandler(upstream.URL)
			if err != nil {
				t.Fatal(err)
			}
			proxy := httptest.NewServer(handler)
			defer proxy.Close()

			// 1. Host/Origin protection enforced on proxy.
			if err := probeMemoryServiceProtection(context.Background(), proxy.URL); err != nil {
				t.Fatalf("protection check failed: %v", err)
			}

			// 2. Standard probe handshake passes (including custom instructions & read-only tools).
			if err := probeMemoryService(context.Background(), proxy.URL); err != nil {
				t.Fatalf("probeMemoryService failed: %v", err)
			}

			// 3. Direct initialize confirms instructions rewrite.
			post := func(body string) *http.Response {
				req, err := http.NewRequest(http.MethodPost, proxy.URL, strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				return resp
			}
			initResp := post(`{"jsonrpc":"2.0","id":10,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
			rawInit, err := readMemoryRPC(initResp, 10)
			if err != nil {
				t.Fatal(err)
			}
			var initObj struct {
				Instructions string `json:"instructions"`
			}
			if err := json.Unmarshal(rawInit, &initObj); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(initObj.Instructions, "Hourglass") || !strings.Contains(initObj.Instructions, "search_notes") {
				t.Fatalf("unexpected instructions: %q", initObj.Instructions)
			}

			// 4. tools/list excludes all mutation tools and enhances search_notes description.
			listResp := post(`{"jsonrpc":"2.0","id":11,"method":"tools/list"}`)
			rawList, err := readMemoryRPC(listResp, 11)
			if err != nil {
				t.Fatal(err)
			}
			var listObj struct {
				Tools []struct {
					Name        string `json:"name"`
					Description string `json:"description"`
				} `json:"tools"`
			}
			if err := json.Unmarshal(rawList, &listObj); err != nil {
				t.Fatal(err)
			}
			if len(listObj.Tools) != 2 {
				t.Fatalf("expected 2 read-only tools, got %d: %+v", len(listObj.Tools), listObj.Tools)
			}
			if !strings.Contains(listObj.Tools[0].Description, "[Hourglass read-only KB recall") {
				t.Fatalf("search_notes description not enhanced: %q", listObj.Tools[0].Description)
			}

			// 5. Direct write_note call is rejected locally without hitting upstream.
			writeResp := post(`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"write_note","arguments":{}}}`)
			defer writeResp.Body.Close()
			writeBody, _ := io.ReadAll(writeResp.Body)
			if !bytes.Contains(writeBody, []byte("read-only")) {
				t.Fatalf("expected read-only rejection, got: %s", writeBody)
			}

			// 6. Read-only search_notes call still forwards cleanly to upstream.
			readResp := post(`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"search_notes","arguments":{"query":"test"}}}`)
			if _, err := readMemoryRPC(readResp, 13); err != nil {
				t.Fatalf("read-only call failed: %v", err)
			}

			mu.Lock()
			defer mu.Unlock()
			for _, call := range upstreamCalls {
				if call == "tools/call:write_note" {
					t.Fatal("write_note was forwarded to upstream")
				}
			}
		})
	}
}
