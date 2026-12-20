package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"time"

	"github.com/sirupsen/logrus"
)

// 只允许管理员配置的接收域名。连接时再检查实际 IP，保留原始 TLS 主机名。
func validCallback(raw, host string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host == host && u.Hostname() == host && host != "" && u.User == nil && u.Fragment == ""
}

func publicDestination(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	if ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip) {
		return false
	}
	for _, block := range []string{"100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20"} {
		if netip.MustParsePrefix(block).Contains(ip) {
			return false
		}
	}
	return true
}

func webhookClient() *http.Client {
	d := net.Dialer{}
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if !publicDestination(ip) {
					continue
				}
				conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
			}
			return nil, errors.New("回调地址不可用")
		}}}
}

func (e *eventServer) post(ctx context.Context, s *subscription, id string, body []byte) (int, []byte) {
	if !validCallback(s.URL, e.host) {
		return 0, nil
	}
	status, data := e.postTo(ctx, e.primary, s, id, body, 10*time.Second)
	// 限流由队列退避。仅在网络、超时或服务端故障时切到备用入口。
	if e.fallback.url == "" || ctx.Err() != nil || (status != 0 && status != 408 && status < 500) {
		return status, data
	}
	logrus.Warnf("私信事件主投递失败，尝试备用入口 http=%d", status)
	if !e.fallbackReady(ctx) {
		return 0, nil
	}
	return e.postTo(ctx, e.fallback, s, id, body, 10*time.Second)
}

// 零副本启动可能超过 45 秒。只重试不含凭证和事件数据的健康检查，就绪后再签名。
func (e *eventServer) fallbackReady(ctx context.Context) bool {
	u, err := url.Parse(e.fallback.url)
	if err != nil {
		return false
	}
	ctx, stop := context.WithTimeout(ctx, 80*time.Second)
	defer stop()
	for delay := time.Second; ctx.Err() == nil; delay = min(8*time.Second, delay*2) {
		probe, cancel := context.WithTimeout(ctx, 20*time.Second)
		req, err := http.NewRequestWithContext(probe, http.MethodGet, u.JoinPath("..", "health").String(), nil)
		if err != nil {
			cancel()
			return false
		}
		resp, err := e.client.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		cancel()
		if err == nil && resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout {
			return resp.StatusCode == http.StatusOK
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(delay):
		}
	}
	return false
}

func (e *eventServer) postTo(ctx context.Context, service deliveryService, s *subscription, id string, body []byte, timeout time.Duration) (int, []byte) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	endpoint := s.URL
	if service.url != "" {
		endpoint = service.url
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	sign := func(key []byte) string {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(id + "." + ts + "."))
		mac.Write(body)
		return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	sig := sign(s.Key)
	if time.Now().Before(s.RotateUntil) {
		sig += " " + sign(s.Previous)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", ts)
	req.Header.Set("webhook-signature", sig)
	req.Header.Set("X-MCP-Subscription-Id", s.ID)
	// 独立投递服务只接触签名后的请求，回调地址不进入访问日志。
	if service.url != "" {
		req.Header.Set("Authorization", "Bearer "+service.token)
		req.Header.Set("X-MCP-Callback", s.URL)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, data
}
