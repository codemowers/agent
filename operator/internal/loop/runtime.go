package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// RuntimeCall talks only to the operator's stateless execution-bound endpoint.
func RuntimeCall(ctx context.Context, endpoint, tokenFile, name string, args any, out any) error {
	token, err := os.ReadFile(tokenFile)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "codemowers-agent (+https://github.com/codemowers/agent)")
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("operator HTTP %d", res.StatusCode)
	}
	var response struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(&response); err != nil {
		return err
	}
	if response.Error != nil {
		return fmt.Errorf("operator: %s", response.Error.Message)
	}
	if response.Result.IsError {
		return fmt.Errorf("operator tool failed")
	}
	if out != nil {
		if len(response.Result.Content) != 1 {
			return fmt.Errorf("invalid operator result")
		}
		return json.Unmarshal([]byte(response.Result.Content[0].Text), out)
	}
	return nil
}
