package release

import (
	"atom-installer/internal/platform"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	UpdateManifestName   = "atom-update-manifest.json"
	packageSignatureName = "package-signature.json"
	ReleaseBase          = "https://github.com/jasonxtt/atom/releases/"
	maxUpdatePackage     = 512 << 20
	MaxUploadPackage     = 256 << 20
	maxUpdateManifest    = 64 << 10
	maxPackageSignature  = 512 << 10
)

// The release builder embeds the public key in all four installer binaries.
var updatePublicKey string
var ReleaseVersion = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)
var packagePlatforms = []string{"amd64", "arm64", "amd64-musl", "arm64-musl"}

type ReleaseAsset struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type UpdateRelease struct {
	Version string                  `json:"version"`
	Assets  map[string]ReleaseAsset `json:"assets"`
}

type SignedRelease struct {
	Payload   []byte `json:"payload"`
	Signature []byte `json:"signature"`
}

type PackageFile struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type SignedPackage struct {
	Version string                 `json:"version"`
	Arch    string                 `json:"arch"`
	Libc    string                 `json:"libc"`
	Files   map[string]PackageFile `json:"files"`
}

func ReleasePackageName(version, plat string) string {
	return "atom-" + version + "-linux-" + plat + ".tar.gz"
}

func UpdatePlatform(arch, distro string) (string, error) {
	if err := platform.CheckArch(arch); err != "" {
		return "", fmt.Errorf("%s", err)
	}
	switch distro {
	case "alpine":
		return arch + "-musl", nil
	case "debian", "ubuntu":
		return arch, nil
	default:
		return "", fmt.Errorf("当前系统没有对应的 Atom 升级包")
	}
}

func VerifyRelease(raw []byte, public ed25519.PublicKey) (*UpdateRelease, error) {
	var signed SignedRelease
	if len(public) != ed25519.PublicKeySize || json.Unmarshal(raw, &signed) != nil ||
		!ed25519.Verify(public, signed.Payload, signed.Signature) {
		return nil, fmt.Errorf("升级清单签名无效")
	}
	var release UpdateRelease
	if err := json.Unmarshal(signed.Payload, &release); err != nil ||
		!ReleaseVersion.MatchString(release.Version) || len(release.Assets) != len(packagePlatforms) {
		return nil, fmt.Errorf("升级清单格式无效")
	}
	for _, platform := range packagePlatforms {
		asset := release.Assets[platform]
		hash, err := hex.DecodeString(asset.SHA256)
		if asset.Name != ReleasePackageName(release.Version, platform) || asset.Size <= 0 ||
			asset.Size > maxUpdatePackage || err != nil || len(hash) != 32 {
			return nil, fmt.Errorf("升级清单中的 %s 安装包无效", platform)
		}
	}
	return &release, nil
}

func ReadReleaseKey(path string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf("升级签名密钥必须是 PKCS#8 PEM 格式")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	private, ok := key.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("升级签名密钥必须是 Ed25519")
	}
	return private, nil
}

func SignUpdateRelease(dir, version string, key ed25519.PrivateKey) error {
	if !ReleaseVersion.MatchString(version) {
		return fmt.Errorf("版本必须是 X.Y.Z")
	}
	release := UpdateRelease{Version: version, Assets: make(map[string]ReleaseAsset)}
	for _, plat := range packagePlatforms {
		name := ReleasePackageName(version, plat)
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		release.Assets[plat] = ReleaseAsset{name, info.Size(), platform.FileSHA256(path)}
	}
	payload, err := json.Marshal(release)
	if err != nil {
		return err
	}
	envelope := SignedRelease{payload, ed25519.Sign(key, payload)}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	if _, err := VerifyRelease(raw, key.Public().(ed25519.PublicKey)); err != nil {
		return err
	}
	return platform.WriteJSON(filepath.Join(dir, UpdateManifestName), envelope)
}

func DecodeUpdatePublicKey() (ed25519.PublicKey, error) {
	key, err := base64.RawStdEncoding.DecodeString(updatePublicKey)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("此安装包没有配置升级签名公钥")
	}
	return ed25519.PublicKey(key), nil
}

func validPackageTarget(arch, libc string) bool {
	return (arch == "amd64" || arch == "arm64") && (libc == "glibc" || libc == "musl")
}

func validPackageRelPath(rel string) bool {
	if rel == "" || rel == "." || rel == packageSignatureName || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") {
		return false
	}
	clean := path.Clean(rel)
	return clean == rel && clean != ".." && !strings.HasPrefix(clean, "../")
}

func SignPackageDir(dir, version, arch, libc string, key ed25519.PrivateKey) error {
	if !ReleaseVersion.MatchString(version) {
		return fmt.Errorf("版本必须是 X.Y.Z")
	}
	if !validPackageTarget(arch, libc) {
		return fmt.Errorf("无效的架构或 libc：%s/%s", arch, libc)
	}
	files := make(map[string]PackageFile)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			return nil
		}
		if rel == packageSignatureName {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("安装包包含非普通文件：%s", rel)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		sum := platform.FileSHA256(p)
		if len(sum) != 64 {
			return fmt.Errorf("无法计算 %s 的 SHA-256", rel)
		}
		files[rel] = PackageFile{Size: info.Size(), SHA256: sum}
		return nil
	})
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("安装包目录为空")
	}
	payload, err := json.Marshal(SignedPackage{Version: version, Arch: arch, Libc: libc, Files: files})
	if err != nil {
		return err
	}
	envelope := SignedRelease{Payload: payload, Signature: ed25519.Sign(key, payload)}
	if err := platform.WriteJSON(filepath.Join(dir, packageSignatureName), envelope); err != nil {
		return err
	}
	_, err = VerifyPackageDir(dir, key.Public().(ed25519.PublicKey))
	return err
}

func VerifyPackageDir(dir string, public ed25519.PublicKey) (*SignedPackage, error) {
	if len(public) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("安装包签名无效")
	}
	sigPath := filepath.Join(dir, packageSignatureName)
	info, err := os.Lstat(sigPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxPackageSignature {
		return nil, fmt.Errorf("安装包缺少有效的官方签名文件")
	}
	raw, err := os.ReadFile(sigPath)
	if err != nil {
		return nil, fmt.Errorf("无法读取安装包签名")
	}
	var signed SignedRelease
	if json.Unmarshal(raw, &signed) != nil || !ed25519.Verify(public, signed.Payload, signed.Signature) {
		return nil, fmt.Errorf("安装包签名无效")
	}
	var pkg SignedPackage
	if json.Unmarshal(signed.Payload, &pkg) != nil || !ReleaseVersion.MatchString(pkg.Version) ||
		!validPackageTarget(pkg.Arch, pkg.Libc) || len(pkg.Files) == 0 {
		return nil, fmt.Errorf("安装包签名内容无效")
	}
	for rel, entry := range pkg.Files {
		hash, err := hex.DecodeString(entry.SHA256)
		if !validPackageRelPath(rel) || entry.Size < 0 || entry.Size > maxUpdatePackage || err != nil || len(hash) != 32 {
			return nil, fmt.Errorf("安装包签名清单无效")
		}
	}
	seen := 0
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("安装包包含非普通文件：%s", rel)
		}
		if rel == packageSignatureName {
			return nil
		}
		want, ok := pkg.Files[rel]
		if !ok {
			return fmt.Errorf("安装包包含未签名文件：%s", rel)
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		if st.Size() != want.Size || !strings.EqualFold(platform.FileSHA256(p), want.SHA256) {
			return fmt.Errorf("安装包文件 %s 校验失败", rel)
		}
		seen++
		return nil
	})
	if err != nil {
		return nil, err
	}
	if seen != len(pkg.Files) {
		return nil, fmt.Errorf("安装包缺少已签名文件")
	}
	return &pkg, nil
}

func ReleaseSigningCommand(command string, args []string) error {
	if (command == "update-public-key" && len(args) != 1) ||
		(command == "sign-update" && len(args) != 3) ||
		(command == "sign-package" && len(args) != 5) {
		return fmt.Errorf("usage: update-public-key KEY | sign-update KEY DIST VERSION | sign-package KEY PKG_DIR VERSION ARCH LIBC")
	}
	key, err := ReadReleaseKey(args[0])
	if err != nil {
		return err
	}
	switch command {
	case "update-public-key":
		fmt.Println(base64.RawStdEncoding.EncodeToString(key.Public().(ed25519.PublicKey)))
		return nil
	case "sign-update":
		return SignUpdateRelease(args[1], args[2], key)
	case "sign-package":
		return SignPackageDir(args[1], args[2], args[3], args[4], key)
	default:
		return fmt.Errorf("unknown signing command %s", command)
	}
}

// SetUpdatePublicKey initializes the embedded release verification key.
func SetUpdatePublicKey(key string) { updatePublicKey = key }

// UpdatePublicKey returns the configured base64 public key.
func UpdatePublicKey() string { return updatePublicKey }
