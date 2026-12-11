package release

import (
	"atom-installer/internal/platform"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

var UpdateMirrors = []string{"https://gh-proxy.com/", "https://ghfast.top/", "https://down.mxw.xx.kg/", "https://gh.noki.icu/"}

type DownloadSource struct {
	Name   string
	Proxy  *url.URL
	Prefix string
}

func UpdateSources(port int) []DownloadSource {
	var sources []DownloadSource
	if port > 0 && port <= 65535 {
		proxy := &url.URL{Scheme: "socks5h", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port))}
		sources = append(sources, DownloadSource{Name: "本机 mixed · " + proxy.Host, Proxy: proxy})
	}
	sources = append(sources, DownloadSource{Name: "GitHub 直连"})
	mirrors := UpdateMirrors
	if list, ok := os.LookupEnv("ATOM_MIRRORS"); ok { // install.sh passes on the prefixes it was given
		mirrors = strings.Fields(list)
	}
	for _, prefix := range mirrors {
		sources = append(sources, DownloadSource{Name: strings.TrimPrefix(strings.TrimSuffix(prefix, "/"), "https://"), Prefix: prefix})
	}
	return sources
}

func (source DownloadSource) Fetch(address string, timeout time.Duration, consume func(io.Reader) error) error {
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 6 * time.Second}).DialContext,
		TLSHandshakeTimeout:   6 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		DisableCompression:    true,
	}
	defer transport.CloseIdleConnections()
	if source.Proxy != nil {
		transport.Proxy = http.ProxyURL(source.Proxy)
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "https" || len(via) >= 8 {
				return fmt.Errorf("无效的下载重定向")
			}
			return nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", source.Prefix+address, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		// Signed asset URLs can carry query credentials; omit them from logs and the API.
		if failure, ok := err.(*url.Error); ok {
			err = failure.Err
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("下载返回 HTTP %d", resp.StatusCode)
	}
	// An unresponsive or persistently slow source must not consume the full
	// package deadline while faster fallback sources remain.
	var progress chan int64
	if timeout > time.Minute {
		progress = make(chan int64, 1)
		go func() {
			ticker := time.NewTicker(10 * time.Second)
			defer ticker.Stop()
			var total int64
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if total < 512000 {
						cancel()
						return
					}
					total = 0
				case count := <-progress:
					total += count
				}
			}
		}()
	}
	return consume(downloadReader{resp.Body, progress, ctx})
}

type downloadReader struct {
	io.Reader
	progress chan<- int64
	ctx      context.Context
}

func (r downloadReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 && r.progress != nil {
		select {
		case r.progress <- int64(n):
		case <-r.ctx.Done():
		}
	}
	return n, err
}

func TrySources(sources []DownloadSource, log platform.Logger, current func(string), attempt func(DownloadSource) error) error {
	var last error
	for _, source := range sources {
		current(source.Name)
		log.Logf("尝试 %s", source.Name)
		if err := attempt(source); err != nil {
			last = err
			log.Logf("%s：%v", source.Name, err)
			continue
		}
		return nil
	}
	return fmt.Errorf("所有下载来源均失败：%w", last)
}

func FetchUpdateRelease(address, expected string, sources []DownloadSource, log platform.Logger, current func(string)) (*UpdateRelease, error) {
	key, err := base64.RawStdEncoding.DecodeString(updatePublicKey)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("此安装包没有配置在线升级公钥")
	}
	var result *UpdateRelease
	err = TrySources(sources, log, current, func(source DownloadSource) error {
		return source.Fetch(address, 15*time.Second, func(reader io.Reader) error {
			raw, err := io.ReadAll(io.LimitReader(reader, maxUpdateManifest+1))
			if err != nil {
				return err
			}
			if len(raw) > maxUpdateManifest {
				return fmt.Errorf("升级清单过大")
			}
			release, err := VerifyRelease(raw, key)
			if err != nil {
				return err
			}
			if expected != "" && release.Version != expected {
				return fmt.Errorf("升级清单版本不匹配")
			}
			result = release
			return nil
		})
	})
	return result, err
}

func FetchUpdatePackage(address, target string, asset ReleaseAsset, sources []DownloadSource, log platform.Logger, current func(string)) error {
	return TrySources(sources, log, current, func(source DownloadSource) error {
		return source.Fetch(address, 15*time.Minute, func(reader io.Reader) error {
			return StoreUpdatePackage(target, asset, reader)
		})
	})
}

func StoreUpdatePackage(target string, asset ReleaseAsset, reader io.Reader) error {
	file, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(reader, asset.Size+1))
	closeErr := file.Close()
	if err == nil && (size != asset.Size || !strings.EqualFold(fmt.Sprintf("%x", hash.Sum(nil)), asset.SHA256)) {
		err = fmt.Errorf("升级包大小或 SHA-256 校验失败")
	}
	if err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(target)
	}
	return err
}

// FetchKernel downloads the kernel program of Atom release version for plat to target (mode 0755). The program is
// checked against the release's signed manifest.
func FetchKernel(version, kernel, plat, target string, sources []DownloadSource, log platform.Logger, current func(string)) error {
	route := ReleaseBase + "download/v" + version + "/"
	rel, err := FetchUpdateRelease(route+UpdateManifestName, version, sources, log, current)
	if err != nil {
		return err
	}
	asset, ok := rel.Kernels[kernel][plat]
	if !ok {
		return fmt.Errorf("Atom %s 的发布里没有 %s 内核（%s）", version, kernel, plat)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(filepath.Dir(target), ".kernel-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	archive := filepath.Join(stage, asset.Name)
	if err := FetchUpdatePackage(route+asset.Name, archive, asset, sources, log, current); err != nil {
		return err
	}
	return InstallKernelArchive(archive, target)
}

// InstallKernelArchive unpacks a gzip-compressed kernel program to target (mode 0755), replacing it atomically.
func InstallKernelArchive(archive, target string) error {
	in, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer in.Close()
	gz, err := gzip.NewReader(in)
	if err != nil {
		return fmt.Errorf("内核文件格式无效：%w", err)
	}
	defer gz.Close()
	tmp, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, err = io.Copy(tmp, io.LimitReader(gz, maxKernelProgram))
	if err == nil {
		err = tmp.Chmod(0o755)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(name, target)
	}
	if err != nil {
		os.Remove(name)
	}
	return err
}
