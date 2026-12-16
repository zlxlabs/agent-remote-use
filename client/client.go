package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const streamTimeout = 10 * time.Minute // 文件流式传输与节点拉取同一限时

type Client struct {
	Gateway string
	Token   string
	// Pin 是可选的网关公钥指纹；非空时所有 HTTP 路径都走 pinned transport
	// （tlspin.PinnedHTTPClient），构造不一致会在 c.http()/Stream 处报错。
	Pin  string
	HTTP *http.Client
}

func (c *Client) missingConnection() error {
	var missing []string
	if c.Gateway == "" {
		missing = append(missing, "gateway (--gateway, ARU_GATEWAY)")
	}
	if c.Token == "" {
		missing = append(missing, "token (--token, ARU_TOKEN)")
	}
	if len(missing) == 0 {
		return nil
	}
	path, err := ConfigFilePath()
	if err != nil {
		return err
	}
	return proto.NewError(proto.BAD_REQUEST, "client-config-missing: missing "+strings.Join(missing, ", ")+"; checked "+path)
}

func (c *Client) http() (*http.Client, error) {
	if c.HTTP != nil {
		return c.HTTP, nil
	}
	return tlspin.PinnedHTTPClient(c.Gateway, c.Pin, 60*time.Second)
}

// Stream 发送原始字节流式请求（文件上传/下载不走 JSON）；错误路径解析网关 JSON 错误。
// 调用方负责关闭成功响应的 Body。
func (c *Client) Stream(method, path string, body io.Reader, contentLength int64) (*http.Response, error) {
	return c.StreamWithContext(context.Background(), method, path, body, contentLength)
}

// StreamWithContext sends a raw streaming request bounded by the supplied context.
func (c *Client) StreamWithContext(ctx context.Context, method, path string, body io.Reader, contentLength int64) (*http.Response, error) {
	if err := c.missingConnection(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Gateway+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	// *os.File 不会推导 Content-Length（transport 走 chunked 被网关拒绝），显式声明
	if contentLength >= 0 {
		req.ContentLength = contentLength
	}
	hc, err := tlspin.PinnedHTTPClient(c.Gateway, c.Pin, streamTimeout)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		var pe proto.Error
		if err := json.Unmarshal(raw, &pe); err == nil && pe.Code != "" {
			return nil, &pe
		}
		return nil, proto.NewError(proto.INTERNAL, fmt.Sprintf("http %d: %s", resp.StatusCode, raw))
	}
	return resp, nil
}

func (c *Client) Do(method, path string, in, out any) error {
	return c.DoContext(context.Background(), method, path, in, out)
}

func (c *Client) DoContext(ctx context.Context, method, path string, in, out any) error {
	if err := c.missingConnection(); err != nil {
		return err
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Gateway+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc, err := c.http()
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var pe proto.Error
		if err := json.Unmarshal(raw, &pe); err == nil && pe.Code != "" {
			return &pe
		}
		return proto.NewError(proto.INTERNAL, fmt.Sprintf("http %d: %s", resp.StatusCode, raw))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}
