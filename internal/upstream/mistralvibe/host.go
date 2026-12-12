// Package mistralvibe runs the pinned Magpie plugin behind a private loopback transport.
package mistralvibe

import (
	"bufio"
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
)

//go:embed plugin/* host.mjs openai.mjs
var scripts embed.FS

type Model struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Limit struct {
		Context int `json:"context"`
		Output  int `json:"output"`
	} `json:"limit"`
	Capabilities map[string]any `json:"capabilities"`
	Reasoning    bool           `json:"reasoning,omitempty"`
	Variants     map[string]any `json:"variants,omitempty"`
}

func Models(ctx context.Context, key string, refresh bool) ([]Model, error) {
	var models []Model
	err := JSON(ctx, "models", key, map[string]bool{"refresh": refresh}, &models)
	return models, err
}

type process struct {
	Port   int
	Secret string
	stdin  io.WriteCloser
}

var mu sync.Mutex
var running *process
var client = &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func host(ctx context.Context) (*process, error) {
	mu.Lock()
	defer mu.Unlock()
	if running != nil {
		return running, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	node, err := resolveNode(ctx)
	if err != nil {
		return nil, fmt.Errorf("Mistral Vibe: %w", err)
	}
	dir, err := os.MkdirTemp("", "wb2api-vibe-host-")
	if err != nil {
		return nil, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			os.RemoveAll(dir)
		}
	}()
	if err = os.CopyFS(dir, scripts); err != nil {
		return nil, err
	}
	cmd := exec.Command(node, filepath.Join(dir, "host.mjs"))
	if dataDir != "" && os.Getenv("XDG_DATA_HOME") == "" && os.Getenv("HOME") == "" {
		cmd.Env = append(os.Environ(), "XDG_DATA_HOME="+dataDir)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	p := &process{}
	p.stdin, err = cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, fmt.Errorf("start Mistral Vibe host (Node.js 22+ required): %w", err)
	}
	line, err := bufio.NewReader(stdout).ReadBytes('\n')
	if err != nil || json.Unmarshal(line, p) != nil || p.Port <= 0 || p.Secret == "" {
		cmd.Process.Kill()
		cmd.Wait()
		return nil, fmt.Errorf("Mistral Vibe host failed to initialize")
	}
	running = p
	cleanup = false
	go func() {
		cmd.Wait()
		p.stdin.Close()
		os.RemoveAll(dir)
		mu.Lock()
		if running == p {
			running = nil
		}
		mu.Unlock()
	}()
	return p, nil
}

func Close() {
	mu.Lock()
	defer mu.Unlock()
	if running != nil {
		running.stdin.Close()
		running = nil
	}
}

func Call(ctx context.Context, path, key string, body []byte, headers http.Header) (*http.Response, error) {
	p, err := host(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", fmt.Sprintf("http://127.0.0.1:%d/%s", p.Port, path), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.Secret)
	req.Header.Set("X-Vibe-Key", key)
	for _, h := range []string{"X-Magpie-Session", "X-Magpie-Subagent", "X-Magpie-Effort"} {
		if v := headers.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	return client.Do(req)
}

func JSON(ctx context.Context, path, key string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	resp, err := Call(ctx, path, key, b, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		var problem struct{ Error struct{ Message string } }
		_ = json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&problem)
		return fmt.Errorf("Mistral Vibe: %s (%d)", problem.Error.Message, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
