package subscription

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type ParsedProxy struct {
	Protocol    string `json:"protocol"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	UUID        string `json:"uuid,omitempty"`
	Password    string `json:"password,omitempty"`
	Method      string `json:"method,omitempty"`
	Flow        string `json:"flow,omitempty"`
	Security    string `json:"security,omitempty"`
	Network     string `json:"network,omitempty"`
	SNI         string `json:"sni,omitempty"`
	PublicKey   string `json:"publicKey,omitempty"`
	ShortID     string `json:"shortId,omitempty"`
	Path        string `json:"path,omitempty"`
	Secret      string `json:"secret,omitempty"`
	Remark      string `json:"remark,omitempty"`
	RawURI      string `json:"rawUri"`
	// Fingerprint is the uTLS client fingerprint (fp param), e.g. chrome,
	// firefox, safari. Reality servers may reject mismatched fingerprints.
	Fingerprint string `json:"fingerprint,omitempty"`
	// HostHeader is the HTTP host header for ws/xhttp transports (host param),
	// which often differs from the TLS SNI.
	HostHeader string `json:"hostHeader,omitempty"`
	// Cipher is the vmess security cipher (scy field), e.g. auto,
	// aes-128-gcm, chacha20-poly1305.
	Cipher string `json:"cipher,omitempty"`
	// ALPN is the comma-separated alpn param, e.g. "h2,http/1.1".
	ALPN string `json:"alpn,omitempty"`
}

type TestResult struct {
	URI        string  `json:"uri"`
	Protocol   string  `json:"protocol"`
	Host       string  `json:"host"`
	Port       int     `json:"port"`
	Working    bool    `json:"working"`
	LatencyMs  int64   `json:"latencyMs"`
	SpeedMbps  float64 `json:"speedMbps,omitempty"`
	Error      string  `json:"error,omitempty"`
}

type ImportResult struct {
	Parsed    []ParsedProxy          `json:"parsed"`
	Tested    []TestResult           `json:"tested"`
	Working   []SingboxOutbound      `json:"working"`
	FailCount int                    `json:"failCount"`
	TotalURLs int                    `json:"totalUrls"`
}

type SingboxOutbound struct {
	Tag       string                 `json:"tag"`
	Config    map[string]interface{} `json:"config"`
	LatencyMs int64                  `json:"latencyMs"`
	SpeedMbps float64                `json:"speedMbps,omitempty"`
	Remark    string                 `json:"remark"`
	RawURI    string                 `json:"rawUri"`
}

var httpClient = &http.Client{
	Timeout: 60 * time.Second,
}

func FetchSubscription(urlStr string) ([]string, error) {
	resp, err := httpClient.Get(urlStr)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch subscription: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	raw := strings.TrimSpace(string(body))
	if raw == "" {
		return nil, fmt.Errorf("empty subscription data")
	}

	decoded := raw
	if decodedBytes, err := base64.StdEncoding.DecodeString(raw); err == nil {
		decoded = string(decodedBytes)
	} else if decodedBytes, err := base64.RawStdEncoding.DecodeString(raw); err == nil {
		decoded = string(decodedBytes)
	} else if decodedBytes, err := base64.URLEncoding.DecodeString(raw); err == nil {
		decoded = string(decodedBytes)
	} else if decodedBytes, err := base64.RawURLEncoding.DecodeString(raw); err == nil {
		decoded = string(decodedBytes)
	}

	lines := strings.Split(strings.TrimSpace(decoded), "\n")
	uris := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		uris = append(uris, line)
	}
	return uris, nil
}

func ParseAll(uris []string) []ParsedProxy {
	parsed := make([]ParsedProxy, 0, len(uris))
	for _, uri := range uris {
		if p := ParseURI(uri); p != nil {
			p.RawURI = uri
			parsed = append(parsed, *p)
		}
	}
	return parsed
}

func ParseURI(raw string) *ParsedProxy {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		return nil
	}

	u, err := url.Parse(raw)
	if err != nil {
		return nil
	}

	protocol := strings.ToLower(u.Scheme)
	remark := strings.TrimSpace(u.Fragment)

	switch protocol {
	case "vless":
		return parseVLESS(u, raw, remark)
	case "vmess":
		return parseVMess(u, raw, remark)
	case "trojan":
		return parseTrojan(u, raw, remark)
	case "ss":
		return parseShadowsocks(u, raw, remark)
	case "hysteria2", "hy2":
		return parseHysteria2(u, raw, remark)
	case "tuic":
		return parseTUIC(u, raw, remark)
	case "tg":
		if strings.EqualFold(u.Host, "proxy") {
			return parseTelegramProxy(u, raw, remark)
		}
		return nil
	case "http", "https":
		if isTelegramProxyLink(u) {
			return parseTelegramProxy(u, raw, remark)
		}
		return nil
	default:
		return nil
	}
}

func isTelegramProxyLink(u *url.URL) bool {
	switch strings.ToLower(u.Host) {
	case "t.me", "telegram.me", "telegram.dog":
		return strings.HasPrefix(strings.ToLower(u.Path), "/proxy")
	}
	return false
}

func parseTelegramProxy(u *url.URL, raw, remark string) *ParsedProxy {
	q := u.Query()
	host := strings.TrimSpace(q.Get("server"))
	secret := strings.ToLower(strings.TrimSpace(q.Get("secret")))
	port, err := strconv.Atoi(strings.TrimSpace(q.Get("port")))
	if host == "" || secret == "" || err != nil || port < 1 || port > 65535 {
		return nil
	}
	if _, err := hex.DecodeString(secret); err != nil {
		return nil
	}
	if remark == "" {
		remark = fmt.Sprintf("MTProto %s:%d", host, port)
	}
	return &ParsedProxy{
		Protocol: "mtproto",
		Host:     host,
		Port:     port,
		Secret:   secret,
		Remark:   remark,
	}
}

func parseVLESS(u *url.URL, raw, remark string) *ParsedProxy {
	host, port, err := splitHostPort(u.Host)
	if err != nil {
		return nil
	}

	q := u.Query()
	p := &ParsedProxy{
		Protocol:    "vless",
		Host:        host,
		Port:        port,
		UUID:        strings.TrimPrefix(u.User.String(), ":"),
		Flow:        q.Get("flow"),
		Security:    q.Get("security"),
		Network:     q.Get("type"),
		SNI:         q.Get("sni"),
		PublicKey:   q.Get("pbk"),
		ShortID:     q.Get("sid"),
		Path:        q.Get("path"),
		Remark:      remark,
		Fingerprint: q.Get("fp"),
		HostHeader:  q.Get("host"),
		ALPN:        q.Get("alpn"),
	}
	if p.Security == "" {
		p.Security = "none"
	}
	if p.Network == "" {
		p.Network = "tcp"
	}
	return p
}

// flexibleInt accepts integers encoded as JSON numbers or strings, which both
// appear in vmess links produced by different subscription providers.
type flexibleInt int

func (n *flexibleInt) UnmarshalJSON(data []byte) error {
	raw := strings.TrimSpace(string(data))
	if raw == "null" || raw == `""` {
		*n = 0
		return nil
	}
	raw = strings.Trim(raw, `"`)
	if raw == "" {
		*n = 0
		return nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return fmt.Errorf("invalid number %q", raw)
	}
	*n = flexibleInt(int(v))
	return nil
}

func parseVMess(u *url.URL, raw, remark string) *ParsedProxy {
	var vmessConfig struct {
		Add  string      `json:"add"`
		Host string      `json:"host"`
		Sni  string      `json:"sni"`
		Port flexibleInt `json:"port"`
		Ps   string      `json:"ps"`
		ID   string      `json:"id"`
		Aid  flexibleInt `json:"aid"`
		Net  string      `json:"net"`
		Type string      `json:"type"`
		TLS  string      `json:"tls"`
		Path string      `json:"path"`
		Scy  string      `json:"scy"`
		Alpn string      `json:"alpn"`
	}

	rawConfig := raw
	after := strings.TrimPrefix(raw, "vmess://")
	if decoded, err := base64.StdEncoding.DecodeString(after); err == nil {
		rawConfig = string(decoded)
	} else if decoded, err := base64.RawStdEncoding.DecodeString(after); err == nil {
		rawConfig = string(decoded)
	} else if decoded, err := base64.URLEncoding.DecodeString(after); err == nil {
		rawConfig = string(decoded)
	} else if decoded, err := base64.RawURLEncoding.DecodeString(after); err == nil {
		rawConfig = string(decoded)
	}

	if err := json.Unmarshal([]byte(rawConfig), &vmessConfig); err != nil {
		return nil
	}

	host := vmessConfig.Add
	port := int(vmessConfig.Port)
	remark2 := vmessConfig.Ps
	if remark2 == "" {
		remark2 = remark
	}

	sni := vmessConfig.Host
	if vmessConfig.Sni != "" {
		sni = vmessConfig.Sni
	}

	security := "none"
	if vmessConfig.TLS == "tls" {
		security = "tls"
	}

	p := &ParsedProxy{
		Protocol:    "vmess",
		Host:        host,
		Port:        port,
		UUID:        vmessConfig.ID,
		Security:    security,
		Network:     vmessConfig.Net,
		SNI:         sni,
		Path:        vmessConfig.Path,
		Remark:      remark2,
		HostHeader:  vmessConfig.Host,
		Cipher:      vmessConfig.Scy,
		ALPN:        vmessConfig.Alpn,
	}
	if p.Network == "" {
		p.Network = "tcp"
	}
	return p
}

func parseTrojan(u *url.URL, raw, remark string) *ParsedProxy {
	host, port, err := splitHostPort(u.Host)
	if err != nil {
		return nil
	}

	q := u.Query()
	password, _ := u.User.Password()
	if password == "" {
		password = u.User.String()
	}

	p := &ParsedProxy{
		Protocol: "trojan",
		Host:     host,
		Port:     port,
		Password: password,
		Security: "tls",
		SNI:      q.Get("sni"),
		Remark:   remark,
	}
	if p.SNI == "" {
		p.SNI = host
	}
	return p
}

func parseShadowsocks(u *url.URL, raw, remark string) *ParsedProxy {
	userInfo := u.User.String()

	var method, password string
	if idx := strings.Index(userInfo, ":"); idx != -1 {
		methodEncoded := userInfo[:idx]
		password = userInfo[idx+1:]

		methodDecoded, err := base64.StdEncoding.DecodeString(methodEncoded)
		if err == nil {
			method = string(methodDecoded)
		} else {
			method = methodEncoded
		}
	} else {
		decoded, err := base64.StdEncoding.DecodeString(userInfo)
		if err == nil {
			decodedStr := string(decoded)
			if idx2 := strings.Index(decodedStr, ":"); idx2 != -1 {
				method = decodedStr[:idx2]
				password = decodedStr[idx2+1:]
			}
		}
	}

	host, port, err := splitHostPort(u.Host)
	if err != nil {
		return nil
	}

	return &ParsedProxy{
		Protocol: "shadowsocks",
		Host:     host,
		Port:     port,
		Method:   method,
		Password: password,
		Remark:   remark,
	}
}

func parseHysteria2(u *url.URL, raw, remark string) *ParsedProxy {
	host, port, err := splitHostPort(u.Host)
	if err != nil {
		return nil
	}

	q := u.Query()
	password, _ := u.User.Password()
	if password == "" {
		password = u.User.String()
	}

	p := &ParsedProxy{
		Protocol: "hysteria2",
		Host:     host,
		Port:     port,
		Password: password,
		Security: "tls",
		SNI:      q.Get("sni"),
		Remark:   remark,
	}
	if p.SNI == "" {
		p.SNI = host
	}
	return p
}

func parseTUIC(u *url.URL, raw, remark string) *ParsedProxy {
	host, port, err := splitHostPort(u.Host)
	if err != nil {
		return nil
	}

	q := u.Query()
	userInfo := u.User.String()
	var uuid, password string
	if idx := strings.Index(userInfo, ":"); idx != -1 {
		uuid = userInfo[:idx]
		password = userInfo[idx+1:]
	} else {
		uuid = userInfo
		password = userInfo
	}

	p := &ParsedProxy{
		Protocol: "tuic",
		Host:     host,
		Port:     port,
		UUID:     uuid,
		Password: password,
		Security: "tls",
		SNI:      q.Get("sni"),
		Remark:   remark,
	}
	if p.SNI == "" {
		p.SNI = host
	}
	return p
}

const (
	testHost       = "speed.cloudflare.com"
	testPath       = "/__down?bytes=100000"
	testPort       = 80
	testTimeout    = 15 * time.Second
	xrayStartWait  = 800 * time.Millisecond
	xrayStartLimit = 5
	xraySocksLimit = 20
)

var xrayPaths = []string{
	"/usr/local/bin/xray",
	"/usr/local/xray/xray",
	"/opt/homebrew/bin/xray",
}

var socksPortCounter uint32 = 19000

func findXrayBinary() string {
	for _, p := range xrayPaths {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if path, err := exec.LookPath("xray"); err == nil {
		return path
	}
	return ""
}

func nextSocksPort() int {
	return int(atomic.AddUint32(&socksPortCounter, 1))
}

func isXraySupported(p ParsedProxy) bool {
	switch p.Protocol {
	case "vless", "vmess", "trojan", "shadowsocks":
		return true
	}
	return false
}

var (
	xrayVersionOnce sync.Once
	xrayMajorCached = -1
)

// xrayMajorVersion returns the major version of the xray binary, or -1 when
// it cannot be determined. Xray 26 removed the nested settings.vnext /
// settings.servers outbound format, so the config shape depends on it.
func xrayMajorVersion(xrayBin string) int {
	xrayVersionOnce.Do(func() {
		out, err := exec.Command(xrayBin, "version").Output()
		if err != nil {
			return
		}
		fields := strings.Fields(string(out))
		if len(fields) >= 2 && fields[0] == "Xray" {
			if n, err := strconv.Atoi(strings.SplitN(fields[1], ".", 2)[0]); err == nil {
				xrayMajorCached = n
			}
		}
	})
	return xrayMajorCached
}

// xrayNeedsFlatFormat reports whether the xray binary requires the flat
// outbound settings format (Xray 26+). Unknown versions are assumed modern
// since CI installs the latest release.
func xrayNeedsFlatFormat(xrayBin string) bool {
	major := xrayMajorVersion(xrayBin)
	return major >= 26 || major < 0
}

func buildXrayConfig(p ParsedProxy, socksPort int, flat bool) map[string]interface{} {
	inbound := map[string]interface{}{
		"port":     socksPort,
		"listen":   "127.0.0.1",
		"protocol": "socks",
		"settings": map[string]interface{}{
			"auth": "noauth",
			"udp":  false,
		},
	}

	return map[string]interface{}{
		"inbounds":  []map[string]interface{}{inbound},
		"outbounds": []map[string]interface{}{buildXrayOutbound(p, flat)},
		"log":       map[string]interface{}{"loglevel": "error"},
	}
}

func buildXrayOutbound(p ParsedProxy, flat bool) map[string]interface{} {
	streamSettings := buildXrayStreamSettings(p)

	if flat {
		// Xray 26+ flat format: address/port/credentials directly in settings.
		settings := map[string]interface{}{
			"address": p.Host,
			"port":    p.Port,
		}
		switch p.Protocol {
		case "vless":
			settings["id"] = p.UUID
			settings["encryption"] = "none"
			if p.Flow != "" {
				settings["flow"] = p.Flow
			}
		case "vmess":
			settings["id"] = p.UUID
			cipher := p.Cipher
			if cipher == "" {
				cipher = "auto"
			}
			settings["security"] = cipher
		case "trojan":
			settings["password"] = p.Password
		case "shadowsocks":
			method := p.Method
			if method == "" {
				method = "aes-256-gcm"
			}
			settings["method"] = method
			settings["password"] = p.Password
		default:
			return nil
		}
		return map[string]interface{}{
			"protocol":       p.Protocol,
			"settings":       settings,
			"streamSettings": streamSettings,
		}
	}

	switch p.Protocol {
	case "vless":
		return map[string]interface{}{
			"protocol": "vless",
			"settings": map[string]interface{}{
				"vnext": []map[string]interface{}{
					{
						"address": p.Host,
						"port":    p.Port,
						"users": []map[string]interface{}{
							{
								"id":         p.UUID,
								"flow":       p.Flow,
								"encryption": "none",
							},
						},
					},
				},
			},
			"streamSettings": streamSettings,
		}
	case "vmess":
		return map[string]interface{}{
			"protocol": "vmess",
			"settings": map[string]interface{}{
				"vnext": []map[string]interface{}{
					{
						"address": p.Host,
						"port":    p.Port,
						"users": []map[string]interface{}{
							{
								"id": p.UUID,
							},
						},
					},
				},
			},
			"streamSettings": streamSettings,
		}
	case "trojan":
		return map[string]interface{}{
			"protocol": "trojan",
			"settings": map[string]interface{}{
				"servers": []map[string]interface{}{
					{
						"address":  p.Host,
						"port":     p.Port,
						"password": p.Password,
					},
				},
			},
			"streamSettings": streamSettings,
		}
	case "shadowsocks":
		method := p.Method
		if method == "" {
			method = "aes-256-gcm"
		}
		return map[string]interface{}{
			"protocol": "shadowsocks",
			"settings": map[string]interface{}{
				"servers": []map[string]interface{}{
					{
						"address":  p.Host,
						"port":     p.Port,
						"method":   method,
						"password": p.Password,
					},
				},
			},
			"streamSettings": streamSettings,
		}
	}
	return nil
}

func buildXrayStreamSettings(p ParsedProxy) map[string]interface{} {
	network := p.Network
	if network == "" || network == "raw" {
		// "raw" is not an xray transport; it means plain TCP.
		network = "tcp"
	}
	security := p.Security
	if security == "" {
		security = "none"
	}
	settings := map[string]interface{}{
		"network":  network,
		"security": security,
	}

	// hostHeader is the HTTP host header for ws/xhttp transports; it often
	// differs from the TLS SNI and subscriptions set it via the host param.
	hostHeader := p.HostHeader
	if hostHeader == "" {
		hostHeader = p.SNI
	}

	switch network {
	case "ws":
		wsSettings := map[string]interface{}{
			"path": p.Path,
		}
		if hostHeader != "" {
			wsSettings["headers"] = map[string]interface{}{
				"Host": hostHeader,
			}
		}
		settings["wsSettings"] = wsSettings
	case "grpc":
		if p.Path != "" {
			settings["grpcSettings"] = map[string]interface{}{
				"serviceName": p.Path,
			}
		}
	case "xhttp":
		xhttpSettings := map[string]interface{}{}
		if p.Path != "" {
			xhttpSettings["path"] = p.Path
		}
		if hostHeader != "" {
			xhttpSettings["host"] = hostHeader
		}
		if len(xhttpSettings) > 0 {
			settings["xhttpSettings"] = xhttpSettings
		}
	}

	if security == "tls" || security == "reality" {
		sni := p.SNI
		if sni == "" {
			sni = p.Host
		}
		fingerprint := p.Fingerprint
		if fingerprint == "" {
			fingerprint = "chrome"
		}
		if security == "tls" {
			tlsSettings := map[string]interface{}{
				"serverName": sni,
			}
			if p.Fingerprint != "" {
				tlsSettings["fingerprint"] = fingerprint
			}
			if p.ALPN != "" {
				tlsSettings["alpn"] = strings.Split(p.ALPN, ",")
			}
			settings["tlsSettings"] = tlsSettings
		} else if security == "reality" {
			realitySettings := map[string]interface{}{
				"serverName":  sni,
				"fingerprint": fingerprint,
			}
			if p.PublicKey != "" {
				realitySettings["publicKey"] = p.PublicKey
			}
			if p.ShortID != "" {
				realitySettings["shortId"] = p.ShortID
			}
			settings["realitySettings"] = realitySettings
		}
	}

	return settings
}

func socks5CombinedTest(proxyHost string, proxyPort int, timeout time.Duration) (bool, int64, float64) {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", proxyHost, proxyPort), timeout)
	if err != nil {
		return false, 0, 0
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(timeout))

	conn.Write([]byte{0x05, 0x01, 0x00})
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil || resp[0] != 0x05 || resp[1] != 0x00 {
		return false, 0, 0
	}

	domainLen := len(testHost)
	req := make([]byte, 0, 4+1+domainLen+2)
	req = append(req, 0x05, 0x01, 0x00, 0x03, byte(domainLen))
	req = append(req, []byte(testHost)...)
	req = append(req, byte(testPort>>8), byte(testPort))
	conn.Write(req)
	resp = make([]byte, 4)
	if _, err := io.ReadFull(conn, resp); err != nil || resp[1] != 0x00 {
		return false, 0, 0
	}
	switch resp[3] {
	case 0x01:
		io.ReadFull(conn, make([]byte, 6))
	case 0x03:
		dl := make([]byte, 1)
		io.ReadFull(conn, dl)
		io.ReadFull(conn, make([]byte, int(dl[0])+2))
	case 0x04:
		io.ReadFull(conn, make([]byte, 18))
	}

	httpReq := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: Mozilla/5.0 (compatible; Speed-Test/1.0)\r\nConnection: close\r\n\r\n", testPath, testHost)
	conn.Write([]byte(httpReq))

	start := time.Now()
	reader := bufio.NewReader(conn)
	_, err = reader.ReadString('\n')
	if err != nil {
		return false, 0, 0
	}
	latencyMs := time.Since(start).Milliseconds()

	var contentLength int64
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return false, latencyMs, 0
		}
		line = strings.TrimSpace(line)
		if line == "" {
			break
		}
		if strings.HasPrefix(strings.ToLower(line), "content-length:") {
			contentLength, _ = strconv.ParseInt(strings.TrimSpace(line[15:]), 10, 64)
		}
	}
	if contentLength == 0 {
		return false, latencyMs, 0
	}

	downloadStart := time.Now()
	written, _ := io.Copy(io.Discard, reader)
	downloadElapsed := time.Since(downloadStart)
	if written < contentLength/2 {
		return true, latencyMs, 0
	}

	megabits := float64(written) * 8.0 / 1_000_000.0
	seconds := downloadElapsed.Seconds()
	speed := 0.0
	if seconds > 0 {
		speed = math.Round(megabits/seconds*100) / 100
	}
	return true, latencyMs, speed
}

type xrayInstance struct {
	cmd        *exec.Cmd
	socksPort  int
	configPath string
}

func testXrayBatch(proxies []ParsedProxy, indices []int, results []TestResult) {
	xrayBin := findXrayBinary()
	if xrayBin == "" {
		for i, p := range proxies {
			ok, lat := basicTest(p)
			results[indices[i]] = TestResult{
				URI:       p.RawURI,
				Protocol:  p.Protocol,
				Host:      p.Host,
				Port:      p.Port,
				Working:   ok,
				LatencyMs: lat,
			}
		}
		return
	}

	flat := xrayNeedsFlatFormat(xrayBin)
	instances := make([]*xrayInstance, len(proxies))
	var startWg sync.WaitGroup
	startSem := make(chan struct{}, xrayStartLimit)

	for i, p := range proxies {
		startSem <- struct{}{}
		startWg.Add(1)
		go func(i int, p ParsedProxy) {
			defer func() { <-startSem; startWg.Done() }()
			socksPort := nextSocksPort()
			config := buildXrayConfig(p, socksPort, flat)
			configJSON, _ := json.Marshal(config)
			configPath := filepath.Join(os.TempDir(), fmt.Sprintf("xray_%d_%d.json", time.Now().UnixNano(), socksPort))
			os.WriteFile(configPath, configJSON, 0644)

			cmd := exec.Command(xrayBin, "run", "-config", configPath)
			cmd.Start()
			instances[i] = &xrayInstance{cmd: cmd, socksPort: socksPort, configPath: configPath}
		}(i, p)
	}
	startWg.Wait()

	time.Sleep(xrayStartWait)

	var testWg sync.WaitGroup
	testSem := make(chan struct{}, xraySocksLimit)
	var mu sync.Mutex

	for i, inst := range instances {
		if inst == nil {
			continue
		}
		testSem <- struct{}{}
		testWg.Add(1)
		go func(idx int, inst *xrayInstance, p ParsedProxy) {
			defer func() { <-testSem; testWg.Done() }()
			ok, lat, speed := socks5CombinedTest("127.0.0.1", inst.socksPort, testTimeout)
			errStr := ""
			if !ok {
				errStr = "proxy test failed"
			}
			mu.Lock()
			results[idx] = TestResult{
				URI:       p.RawURI,
				Protocol:  p.Protocol,
				Host:      p.Host,
				Port:      p.Port,
				Working:   ok,
				LatencyMs: lat,
				SpeedMbps: speed,
				Error:     errStr,
			}
			mu.Unlock()
		}(indices[i], inst, proxies[i])
	}
	testWg.Wait()

	for _, inst := range instances {
		if inst != nil && inst.cmd != nil && inst.cmd.Process != nil {
			inst.cmd.Process.Kill()
			os.Remove(inst.configPath)
		}
	}
}

func TestAll(proxies []ParsedProxy) []TestResult {
	return TestAllWithConcurrency(proxies, 1000)
}

func TestAllWithConcurrency(proxies []ParsedProxy, batchSize int) []TestResult {
	if len(proxies) == 0 {
		return nil
	}

	results := make([]TestResult, len(proxies))

	var xrayIdxs, mtprotoIdxs, basicIdxs []int
	var xrayProxies, mtprotoProxies, basicProxies []ParsedProxy

	for i, p := range proxies {
		switch {
		case isXraySupported(p):
			xrayProxies = append(xrayProxies, p)
			xrayIdxs = append(xrayIdxs, i)
		case p.Protocol == "mtproto":
			mtprotoProxies = append(mtprotoProxies, p)
			mtprotoIdxs = append(mtprotoIdxs, i)
		default:
			basicProxies = append(basicProxies, p)
			basicIdxs = append(basicIdxs, i)
		}
	}

	for i := 0; i < len(xrayProxies); i += batchSize {
		end := i + batchSize
		if end > len(xrayProxies) {
			end = len(xrayProxies)
		}
		testXrayBatch(xrayProxies[i:end], xrayIdxs[i:end], results)
	}

	fillMTProtoResults(results, mtprotoProxies, mtprotoIdxs)
	fillResults(results, basicProxies, basicIdxs)

	return results
}

func fillResults(results []TestResult, proxies []ParsedProxy, indices []int) {
	if len(proxies) == 0 {
		return
	}
	sem := make(chan struct{}, 100)
	var mu sync.Mutex
	var wg sync.WaitGroup

	for i, p := range proxies {
		sem <- struct{}{}
		wg.Add(1)
		go func(i int, p ParsedProxy) {
			defer func() { <-sem; wg.Done() }()
			ok, lat := basicTest(p)
			mu.Lock()
			results[indices[i]] = TestResult{
				URI:       p.RawURI,
				Protocol:  p.Protocol,
				Host:      p.Host,
				Port:      p.Port,
				Working:   ok,
				LatencyMs: lat,
			}
			mu.Unlock()
		}(i, p)
	}
	wg.Wait()
}

func basicTest(p ParsedProxy) (bool, int64) {
	start := time.Now()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", p.Host, p.Port), 10*time.Second)
	if err != nil {
		return false, time.Since(start).Milliseconds()
	}
	defer conn.Close()
	latency := time.Since(start).Milliseconds()

	if p.Security == "tls" || p.Security == "reality" {
		sni := p.SNI
		if sni == "" {
			sni = p.Host
		}
		// Bound the handshake: servers that accept TCP but never answer
		// (tar-pits) would otherwise block this goroutine indefinitely.
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		tlsConn := tls.Client(conn, &tls.Config{
			ServerName:         sni,
			InsecureSkipVerify: true,
		})
		if err := tlsConn.Handshake(); err != nil {
			return false, time.Since(start).Milliseconds()
		}
		tlsConn.Close()
	}
	return true, latency
}

func ConvertWorking(proxies []ParsedProxy, results []TestResult) []SingboxOutbound {
	working := make([]SingboxOutbound, 0, len(results))
	resultMap := make(map[string]TestResult)
	for _, r := range results {
		resultMap[r.URI] = r
	}

	for _, p := range proxies {
		r, ok := resultMap[p.RawURI]
		if !ok || !r.Working {
			continue
		}
		if isXraySupported(p) && r.SpeedMbps <= 0 {
			continue
		}
		outbound := proxyToSingbox(p)
		// MTProto proxies have no sing-box equivalent; keep them in the
		// working list (nil config) so they are reported but never emitted
		// into generated profiles.
		if outbound == nil && p.Protocol != "mtproto" {
			continue
		}
		tag := fmt.Sprintf("import-%s-%s-%d", p.Protocol, sanitizeTag(p.Host), p.Port)
		working = append(working, SingboxOutbound{
			Tag:       tag,
			Config:    outbound,
			LatencyMs: r.LatencyMs,
			SpeedMbps: r.SpeedMbps,
			Remark:    p.Remark,
			RawURI:    p.RawURI,
		})
	}
	return working
}

func proxyToSingbox(p ParsedProxy) map[string]interface{} {
	switch p.Protocol {
	case "vless":
		return vlessToSingbox(p)
	case "vmess":
		return vmessToSingbox(p)
	case "trojan":
		return trojanToSingbox(p)
	case "shadowsocks":
		return shadowsocksToSingbox(p)
	case "hysteria2":
		return hysteria2ToSingbox(p)
	case "tuic":
		return tuicToSingbox(p)
	default:
		return nil
	}
}

func convertTransport(p ParsedProxy) map[string]interface{} {
	switch p.Network {
	case "ws":
		t := map[string]interface{}{
			"type": "ws",
			"path": p.Path,
		}
		if p.SNI != "" {
			t["headers"] = map[string]interface{}{"Host": p.SNI}
		}
		return t
	case "grpc":
		t := map[string]interface{}{
			"type": "grpc",
		}
		if p.Path != "" {
			t["service_name"] = p.Path
		}
		return t
	}
	return nil
}

func sanitizeFlow(flow string) string {
	if flow == "xtls-rprx-vision" {
		return flow
	}
	return ""
}

func vlessToSingbox(p ParsedProxy) map[string]interface{} {
	outbound := map[string]interface{}{
		"type":        "vless",
		"server":      p.Host,
		"server_port": p.Port,
		"uuid":        p.UUID,
		"flow":        sanitizeFlow(p.Flow),
		"network":     "tcp",
	}

	if p.Security == "tls" || p.Security == "reality" {
		tlsConfig := map[string]interface{}{
			"enabled":     true,
			"insecure":    true,
			"utls": map[string]interface{}{
				"enabled":     true,
				"fingerprint": "chrome",
			},
		}
		if p.SNI != "" {
			tlsConfig["server_name"] = p.SNI
		} else {
			tlsConfig["server_name"] = p.Host
		}
		if p.Security == "reality" && p.PublicKey != "" {
			tlsConfig["reality"] = map[string]interface{}{
				"enabled":    true,
				"public_key": p.PublicKey,
				"short_id":   p.ShortID,
			}
		}
		outbound["tls"] = tlsConfig
	}

	if t := convertTransport(p); t != nil {
		outbound["transport"] = t
	}

	return outbound
}

func vmessToSingbox(p ParsedProxy) map[string]interface{} {
	outbound := map[string]interface{}{
		"type":        "vmess",
		"server":      p.Host,
		"server_port": p.Port,
		"uuid":        p.UUID,
		"network":     "tcp",
	}

	if p.Security == "tls" {
		tlsConfig := map[string]interface{}{
			"enabled":  true,
			"insecure": true,
		}
		if p.SNI != "" {
			tlsConfig["server_name"] = p.SNI
		} else {
			tlsConfig["server_name"] = p.Host
		}
		outbound["tls"] = tlsConfig
	}

	if t := convertTransport(p); t != nil {
		outbound["transport"] = t
	}

	return outbound
}

func trojanToSingbox(p ParsedProxy) map[string]interface{} {
	tlsConfig := map[string]interface{}{
		"enabled":  true,
		"insecure": true,
	}
	if p.SNI != "" {
		tlsConfig["server_name"] = p.SNI
	} else {
		tlsConfig["server_name"] = p.Host
	}

	return map[string]interface{}{
		"type":        "trojan",
		"server":      p.Host,
		"server_port": p.Port,
		"password":    p.Password,
		"tls":         tlsConfig,
	}
}

func shadowsocksToSingbox(p ParsedProxy) map[string]interface{} {
	method := p.Method
	if method == "" {
		method = "aes-256-gcm"
	}
	return map[string]interface{}{
		"type":        "shadowsocks",
		"server":      p.Host,
		"server_port": p.Port,
		"method":      method,
		"password":    p.Password,
		"network":     "tcp",
	}
}

func hysteria2ToSingbox(p ParsedProxy) map[string]interface{} {
	tlsConfig := map[string]interface{}{
		"enabled":     true,
		"insecure":    true,
	}
	if p.SNI != "" {
		tlsConfig["server_name"] = p.SNI
	} else {
		tlsConfig["server_name"] = p.Host
	}

	return map[string]interface{}{
		"type":        "hysteria2",
		"server":      p.Host,
		"server_port": p.Port,
		"password":    p.Password,
		"tls":         tlsConfig,
	}
}

func tuicToSingbox(p ParsedProxy) map[string]interface{} {
	tlsConfig := map[string]interface{}{
		"enabled":     true,
		"insecure":    true,
	}
	if p.SNI != "" {
		tlsConfig["server_name"] = p.SNI
	} else {
		tlsConfig["server_name"] = p.Host
	}

	return map[string]interface{}{
		"type":               "tuic",
		"server":             p.Host,
		"server_port":        p.Port,
		"uuid":               p.UUID,
		"password":           p.Password,
		"congestion_control": "bbr",
		"tls":                tlsConfig,
	}
}

func splitHostPort(hostport string) (string, int, error) {
	host := hostport
	port := 0

	if h, p, err := net.SplitHostPort(hostport); err == nil {
		host = h
		if n, err := fmt.Sscanf(p, "%d", &port); err != nil || n != 1 {
			return "", 0, fmt.Errorf("invalid port: %s", p)
		}
	} else {
		if strings.HasPrefix(hostport, "[") {
			return "", 0, fmt.Errorf("missing port in IPv6 address")
		}
	}

	if host == "" {
		return "", 0, fmt.Errorf("empty host")
	}
	if port == 0 {
		return host, 443, nil
	}

	return host, port, nil
}

func sanitizeTag(s string) string {
	r := strings.NewReplacer(
		".", "-",
		":", "-",
		"/", "-",
		"@", "-",
		" ", "-",
		"_", "-",
	)
	return strings.Trim(r.Replace(strings.ToLower(s)), "-")
}

func ImportSubscription(subURL string) (*ImportResult, error) {
	uris, err := FetchSubscription(subURL)
	if err != nil {
		return nil, fmt.Errorf("fetch failed: %w", err)
	}
	if len(uris) == 0 {
		return nil, fmt.Errorf("no valid URIs found in subscription")
	}

	parsed := ParseAll(uris)
	tested := TestAll(parsed)
	working := ConvertWorking(parsed, tested)

	failCount := 0
	for _, t := range tested {
		if !t.Working {
			failCount++
		}
	}

	return &ImportResult{
		Parsed:    parsed,
		Tested:    tested,
		Working:   working,
		FailCount: failCount,
		TotalURLs: len(uris),
	}, nil
}
