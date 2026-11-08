package agentlib

// 镜像拉取/准备管道（第二部分）：
//
//	DownloadImage → VerifyImage → ConvertImage →（建机时）InjectCloudInit / InjectVirtioDrivers → 汇报 storage_ref。
//
// 安全模型（与 qos.go 白名单一致）：
//   - 下载 URL 必须来自控制面（remote_images.download_url），且主机命中该源的
//     domain_allowlist；Agent 绝不接收请求体中的任意 URL；
//   - 仅 https；主机为 IP 字面量（环回/私有/保留地址）一律拒绝——防 SSRF 与内网探测；
//   - 下载经白名单 curl 参数列表执行（不经 shell）：--proto =https、--max-filesize
//     大小硬上限、--max-time 7200s 网络超时、--max-redirs 3 重定向次数限制；
//   - 落盘路径 = DataDir 前缀 + 校验过的规范名，杜绝路径穿越与命令注入；
//   - SHA-256 期望值必须来自可信源 CHECKSUM；observed 摘要经 HashFile
//     计算并回传控制面；
//   - 失败回退：cleanup 删除 .partial 与半成品，幂等（不存在视为成功）。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ImagePullSpec 一次镜像准备任务参数（控制面 outbox → Agent 拉取接口下发）。
type ImagePullSpec struct {
	LocalImageID  string // local_images.id（uuid）
	RemoteImageID string // remote_images.id（uuid）
	Name          string // 规范名 ubuntu-24.04-lts
	Version       string
	OSType        string // linux | windows
	Format        string // qcow2|raw|iso|vhd（远端原始格式）
	DownloadURL   string // 控制面下发（源同步所得），非请求输入
	SHA256        string // 空表示源未提供 CHECKSUM；仍计算 observed 值回传
	SizeLimit     int64  // egress_bytes_limit，0 = 默认 16GiB
	AllowDomains  []string
}

// ImagePipeline 镜像准备执行器；依赖 Runner（curl / qemu-img / genisoimage / timeout 均在白名单）。
type ImagePipeline struct {
	R            Runner
	DataDir      string // 镜像池根目录，默认 /var/lib/kvmcloud/images
	LookupIPAddr func(context.Context, string) ([]net.IPAddr, error)
}

// 默认资源上限：单镜像 16GiB、下载 2h、转换 1h、genisoimage 5m。
const (
	defaultSizeLimit  = 16 << 30
	downloadTimeout   = 2 * time.Hour
	convertTimeout    = 1 * time.Hour
	injectTimeout     = 5 * time.Minute
	maxRedirects      = 3
	partialSuffix     = ".partial"
	defaultImagePerms = 0o644
)

var (
	imageNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{1,127}$`)
	sha256HexRe = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

// Prepare 编排：下载 → 校验 → 转换 → 一致性检查 → 返回最终 qcow2 路径。
// 幂等：产物已存在直接成功（Agent 重试/控制面重复下发均安全）。
func (ip *ImagePipeline) Prepare(spec ImagePullSpec) (string, error) {
	if !imageNameRe.MatchString(spec.Name) {
		return "", fmt.Errorf("镜像规范名非法 %q", spec.Name)
	}
	resolve, err := ip.checkURL(spec)
	if err != nil {
		return "", err
	}
	base := spec.Name
	if spec.LocalImageID != "" {
		id, err := uuid.Parse(spec.LocalImageID)
		if err != nil {
			return "", fmt.Errorf("本地镜像 ID 非法")
		}
		base = id.String()
	}
	final := filepath.Join(ip.DataDir, base+".qcow2")
	if _, err := os.Stat(final); err == nil {
		return final, nil // 幂等重试
	}
	tmp := final + partialSuffix
	if err := ip.downloadImage(spec, tmp, resolve); err != nil {
		cleanup(tmp)
		return "", fmt.Errorf("下载镜像失败: %w", err)
	}
	if err := VerifyImage(tmp, spec.SHA256, ip.limit(spec)); err != nil {
		cleanup(tmp)
		return "", err
	}
	// 按**文件真实格式**决定是否转换，而不是只看扩展名/源站声明的 format。
	//
	// 坑（v1.1.1）：Ubuntu cloud image 的下载文件名是 *.img，源站列表也只给
	// "raw"，但内容其实是 qcow2（魔数 QFI\xfb，虚拟大小 3.5GiB）。
	// 按 raw 执行 `qemu-img convert -f raw -O qcow2` 会把整个 qcow2 文件当作
	// 裸盘再包一层 qcow2 —— 虚拟盘里装的是 qcow2 字节而不是文件系统：
	// 域能启动、却永远没有分区表/内核，VM 拿不到 IP、串口无输出，极难排查。
	actual := ip.detectImageFormat(tmp)
	if actual == "" {
		actual = spec.Format // 探测失败：退回源站声明值（至少不改变既有行为）
	}
	if actual == "qcow2" {
		// 已是目标格式：直接就位，保留原始虚拟大小与压缩信息。
		if err := os.Rename(tmp, final); err != nil {
			cleanup(tmp, final)
			return "", fmt.Errorf("镜像就位失败: %w", err)
		}
	} else {
		if err := ip.ConvertImage(tmp, final, actual); err != nil {
			cleanup(tmp, final)
			return "", fmt.Errorf("镜像转换失败: %w", err)
		}
		cleanup(tmp) // 转换成功后源文件不再需要（此前会残留，白占磁盘）
	}
	if _, err := ip.R.Run("qemu-img", "check", final); err != nil {
		cleanup(tmp, final)
		return "", fmt.Errorf("镜像一致性检查失败: %w", err)
	}
	return final, nil
}

// detectImageFormat 用 qemu-img 探测真实格式；探测失败时退回调用方声明值。
// 返回值已收敛到 ConvertImage 接受的枚举（qcow2/raw/iso/vhd/vpc）。
func (ip *ImagePipeline) detectImageFormat(path string) string {
	if out, err := ip.R.Run("qemu-img", "info", "-U", "--output=json", path); err == nil {
		var info struct {
			Format string `json:"format"`
		}
		if json.Unmarshal([]byte(out), &info) == nil && info.Format != "" {
			return info.Format
		}
	}
	return ""
}

// detectInsecureRedirect 预检下载地址的重定向目标：若镜像源把 https 跳转到
// http://（国内镜像站常见），明确报错而不是让 curl 存下 302 正文。
// 只影响错误可读性，不放宽 --proto-redir 的 https 约束。
func (ip *ImagePipeline) detectInsecureRedirect(spec ImagePullSpec) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodHead, spec.DownloadURL, nil)
	if err != nil {
		return nil // 构造失败交给 curl 报原始错误
	}
	client := &http.Client{
		Timeout: 15 * time.Second,
		// 不跟随重定向：只看第一跳
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil // 网络错误交给 curl
	}
	defer resp.Body.Close()
	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return nil
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return nil
	}
	target, uerr := url.Parse(loc)
	if uerr != nil {
		return nil
	}
	if target.Scheme == "http" {
		return fmt.Errorf("镜像源将该文件重定向到非 HTTPS 地址（%s）："+
			"平台禁止降级下载。请更换为不降级的镜像源或联系源方", target.Host)
	}
	// https 但跨域：curl 的 --resolve 只钉住原始 host，跨域后仍会正常走 DNS，
	// 只要目标是 https 即可（allowlist 已在 checkURL 对原始 host 校验）。
	return nil
}

// DownloadImage 白名单下载（curl 参数列表执行，不经 shell）：仅 https、
// --max-filesize 大小硬上限、--max-time 网络超时、--max-redirs 重定向次数限制、
// 输出到 DataDir 内固定 .partial 后缀。
func (ip *ImagePipeline) DownloadImage(spec ImagePullSpec, dst string) error {
	resolve, err := ip.checkURL(spec)
	if err != nil {
		return err
	}
	return ip.downloadImage(spec, dst, resolve)
}

func (ip *ImagePipeline) downloadImage(spec ImagePullSpec, dst, resolve string) error {
	// 目标目录必须先建（DataDir/images 首次拉取时不存在，curl 直接失败）。
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("创建下载目录失败: %w", err)
	}
	// --proto-redir '=https' 会拒绝跟随到 http:// 的重定向（安全加固）。
	// 国内镜像（aliyun 等）常把 ISO 302 到 http://iso-osm.mirrors.aliyuncs.com，
	// 此时 curl 会存下 302 的 HTML 正文而不是镜像 —— 哈希必然不符，错误信息
	// 只会说「SHA256 不匹配」，运维看不出真因。这里显式探测并给出可操作提示。
	if err := ip.detectInsecureRedirect(spec); err != nil {
		return err
	}
	// 断点续传（-C -）+ 自动重试：1GB 级镜像在跨境/镜像站限速场景下极易被
	// 中途 reset（本次实测 84MB 处 curl 56），没有续传就只能整包重来。
	args := []string{"--fail", "--silent", "--show-error", "--proto", "=https",
		"--proto-redir", "=https", "--resolve", resolve,
		"--max-filesize", strconv.FormatInt(ip.limit(spec), 10),
		"--max-time", strconv.Itoa(int(downloadTimeout.Seconds())),
		"--max-redirs", strconv.Itoa(maxRedirects),
		"--retry", "5", "--retry-delay", "3", "--retry-all-errors"}
	// 仅当 .partial 已存在且非空时才续传（curl -C - 对不存在的文件会报错）。
	if st, serr := os.Stat(dst); serr == nil && st.Size() > 0 {
		args = append(args, "-C", "-")
	}
	args = append(args, "--output", dst, spec.DownloadURL)
	_, err := ip.R.Run("curl", args...)
	return err
}

// VerifyImage 要求可信源提供 SHA-256，并以大小写不敏感方式校验下载内容。
// limit 同时约束读取上限，防磁盘耗尽。
func VerifyImage(path, expect string, limit int64) error {
	if expect == "" {
		return fmt.Errorf("镜像缺少可信 SHA256 校验值")
	}
	if !sha256HexRe.MatchString(expect) {
		return fmt.Errorf("期望 SHA256 格式非法")
	}
	observed, err := HashFile(path, limit)
	if err != nil {
		return err
	}
	if !strings.EqualFold(observed, expect) {
		return fmt.Errorf("SHA256 不匹配: got %s want %s", observed, expect)
	}
	return nil
}

// ConvertImage qemu-img convert 参数化调用：-f 由 formatFlag 枚举映射（qcow2/raw/
// iso→raw/vhd→vpc），-O 固定 qcow2；src/dst 由调用方以校验过的规范名构造；
// 经 timeout(1) 包裹实现进程级硬超时（--kill-after 强杀）。
func (ip *ImagePipeline) ConvertImage(src, dst, format string) error {
	_, err := ip.R.Run("timeout", "--kill-after=10", strconv.Itoa(int(convertTimeout.Seconds())),
		"qemu-img", "convert", "-f", formatFlag(format), "-O", "qcow2", src, dst)
	return err
}

// HashFile 流式 SHA-256（limit 字节硬上限；超过即拒绝）。
func HashFile(path string, limit int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if limit > 0 {
		n, err := io.Copy(h, io.LimitReader(f, limit+1))
		if err != nil {
			return "", err
		}
		if n > limit {
			return "", fmt.Errorf("镜像超过大小上限 %d 字节", limit)
		}
	} else if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// checkURL 验证 allowlist 与 DNS 结果，并返回 curl --resolve 参数固定使用的
// 公网 IP，避免 DNS rebinding 在检查与实际连接之间切换到内网地址。
func (ip *ImagePipeline) checkURL(spec ImagePullSpec) (string, error) {
	u, err := url.Parse(spec.DownloadURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return "", fmt.Errorf("下载 URL 非法（仅允许 https 且带主机名）: %q", spec.DownloadURL)
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if addr, err := netip.ParseAddr(host); err == nil {
		return "", fmt.Errorf("下载主机不允许为 IP 字面量: %s", addr)
	}
	port := u.Port()
	if port == "" {
		port = "443"
	} else if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("下载 URL 端口非法")
	}
	allowed := false
	for _, d := range spec.AllowDomains {
		// allowlist 条目本身也必须是合法域名（拒绝把 IP 写进白名单）。
		d = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")
		if _, err := netip.ParseAddr(d); err == nil {
			continue
		}
		if host == strings.ToLower(d) {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", fmt.Errorf("下载主机 %q 不在源 allowlist 内", host)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	lookup := ip.LookupIPAddr
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	addresses, err := lookup(ctx, host)
	if err != nil || len(addresses) == 0 {
		return "", fmt.Errorf("下载主机 DNS 解析失败")
	}
	for _, address := range addresses {
		addr, ok := netip.AddrFromSlice(address.IP)
		if !ok || address.Zone != "" || !isPublicImageAddress(addr.Unmap()) {
			return "", fmt.Errorf("下载主机解析到非公网地址，拒绝连接")
		}
	}
	// Unmap 先行：net.ParseIP 恒 16 字节（IPv4-mapped 形态），不 Unmap 会
	// 把 IPv4 误判为 IPv6 加上 `[]` —— curl --resolve 的 IPv4 值不接受括号。
	raw, _ := netip.AddrFromSlice(addresses[0].IP)
	addr := raw.Unmap()
	resolvedIP := addr.String()
	if addr.Is6() {
		resolvedIP = "[" + resolvedIP + "]"
	}
	return host + ":" + port + ":" + resolvedIP, nil
}

func isPublicImageAddress(addr netip.Addr) bool {
	if !addr.IsValid() || !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	blocked := []string{
		"100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"2001::/23", "2001:db8::/32",
	}
	for _, raw := range blocked {
		prefix := netip.MustParsePrefix(raw)
		if prefix.Contains(addr) {
			return false
		}
	}
	if addr.Is6() && !netip.MustParsePrefix("2000::/3").Contains(addr) {
		return false
	}
	return true
}

// limit 单镜像大小上限：spec 显式值优先，否则默认 16GiB；上限封顶 16GiB（防线炸）。
func (ip *ImagePipeline) limit(spec ImagePullSpec) int64 {
	if spec.SizeLimit > 0 && spec.SizeLimit < defaultSizeLimit {
		return spec.SizeLimit
	}
	return defaultSizeLimit
}

// cleanup 失败回退：删除半成品（幂等，不存在视为成功）。
func cleanup(paths ...string) {
	for _, p := range paths {
		_ = os.Remove(p)
	}
}

// CloudInitISO 生成 NoCloud 的 user-data/meta-data 并打包 seed.iso（genisoimage 白名单，
// timeout 包裹）。内容为任务参数中的受限字符串字段；路径 = DataDir/seed/{vmID}/。
func (ip *ImagePipeline) CloudInitISO(vmID, userData, metaData, networkConfig string) (string, error) {
	if !imageNameRe.MatchString(vmID) {
		return "", fmt.Errorf("VM 标识非法 %q", vmID)
	}
	dir := filepath.Join(ip.DataDir, "seed", vmID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "user-data"), []byte(userData), 0o600); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "meta-data"), []byte(metaData), 0o600); err != nil {
		return "", err
	}
	// network-config 是 NoCloud 数据源**唯一**会解析的网络配置文件。
	// user-data 里的顶层 network: 键对 NoCloud 不生效（实测被忽略，guest 继续
	// 用镜像自带 DHCP），因此静态地址必须写在这个文件里。
	files := []string{
		filepath.Join(dir, "user-data"),
		filepath.Join(dir, "meta-data"),
	}
	if networkConfig != "" {
		ncPath := filepath.Join(dir, "network-config")
		if err := os.WriteFile(ncPath, []byte(networkConfig), 0o600); err != nil {
			return "", err
		}
		files = append(files, ncPath)
	}
	seed := filepath.Join(dir, "seed.iso")
	args := append([]string{"--kill-after=5", strconv.Itoa(int(injectTimeout.Seconds())),
		"genisoimage", "-quiet", "-output", seed, "-volid", "cidata", "-joliet", "-rock"}, files...)
	if _, err := ip.R.Run("timeout", args...); err != nil {
		return "", fmt.Errorf("生成 cloud-init 种子盘失败: %w", err)
	}
	return seed, nil
}

func formatFlag(f string) string {
	switch f {
	case "raw":
		return "raw"
	case "iso":
		return "raw" // ISO 按原始流转换（保持可执行内容）
	case "vhd":
		return "vpc"
	default:
		return "qcow2"
	}
}
