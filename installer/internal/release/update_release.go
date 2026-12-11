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
	maxKernelProgram     = 512 << 20 // unpacked; the archive itself is checked against the manifest
)

// The release builder embeds the public key in all installer binaries.
var updatePublicKey string
var ReleaseVersion = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)
var packagePlatforms = []string{"amd64", "arm64", "amd64-musl", "arm64-musl"}
var variantPlatforms = []string{"amd64-v3", "amd64-v3-musl"}

// Kernels are the proxy kernels a release also offers one by one, for the lite packages that carry none.
var Kernels = []string{"sing-box", "mihomo", "sing-box-ref1nd"}

type ReleaseAsset struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// UpdateRelease is the signed release manifest. Assets and Variants are the full packages (all kernels in them)
// under the names installed versions before the lite packages download; Lite are the same packages without the
// kernels, and Kernels the kernel programs by kernel and platform. Both are absent from older manifests.
type UpdateRelease struct {
	Version  string                             `json:"version"`
	Assets   map[string]ReleaseAsset            `json:"assets"`
	Variants map[string]ReleaseAsset            `json:"variants,omitempty"`
	Lite     map[string]ReleaseAsset            `json:"lite,omitempty"`
	Kernels  map[string]map[string]ReleaseAsset `json:"kernels,omitempty"`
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
	Variant string                 `json:"variant,omitempty"`
	Libc    string                 `json:"libc"`
	Files   map[string]PackageFile `json:"files"`
}

func ReleasePackageName(version, plat string) string {
	return "atom-" + version + "-linux-" + plat + ".tar.gz"
}

func ReleaseLiteName(version, plat string) string {
	return "atom-" + version + "-linux-" + plat + "-lite.tar.gz"
}

// ReleaseKernelName is a kernel program, gzip-compressed.
func ReleaseKernelName(version, kernel, plat string) string {
	return "atom-" + version + "-kernel-" + kernel + "-linux-" + plat + ".gz"
}

// PackagePlatform is the platform name of a package: amd64, amd64-v3-musl, arm64-musl, ...
func PackagePlatform(arch, variant, libc string) string {
	plat := arch
	if variant == "v3" {
		plat += "-v3"
	}
	if libc == "musl" {
		plat += "-musl"
	}
	return plat
}

func allPlatforms() []string {
	return append(append([]string{}, packagePlatforms...), variantPlatforms...)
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

// ResolveUpdateAsset selects the release asset for (arch, distro), preferring amd64-v3 when
// amd64V3 is true and the manifest offers the matching v3 variant, otherwise falling back to baseline.
func ResolveUpdateAsset(rel *UpdateRelease, arch, distro string, amd64V3 bool) (ReleaseAsset, string, string, error) {
	basePlat, err := UpdatePlatform(arch, distro)
	if err != nil {
		return ReleaseAsset{}, "", "", err
	}
	libc := "glibc"
	if strings.HasSuffix(basePlat, "-musl") {
		libc = "musl"
	}
	if arch == "amd64" && amd64V3 && rel != nil && len(rel.Variants) > 0 {
		v3Plat := "amd64-v3"
		if libc == "musl" {
			v3Plat = "amd64-v3-musl"
		}
		if asset, ok := rel.Variants[v3Plat]; ok && asset.Name != "" {
			return asset, "v3", libc, nil
		}
	}
	return rel.Assets[basePlat], "", libc, nil
}

func validReleaseAsset(version, plat string, asset ReleaseAsset) bool {
	return validAsset(ReleasePackageName(version, plat), asset)
}

func validAsset(name string, asset ReleaseAsset) bool {
	hash, err := hex.DecodeString(asset.SHA256)
	return asset.Name == name && asset.Size > 0 && asset.Size <= maxUpdatePackage && err == nil && len(hash) == 32
}

func isPlatform(plat string) bool {
	for _, known := range allPlatforms() {
		if plat == known {
			return true
		}
	}
	return false
}

func isKernel(name string) bool {
	for _, kernel := range Kernels {
		if name == kernel {
			return true
		}
	}
	return false
}

func isKnownVariantPlatform(plat string) bool {
	for _, known := range variantPlatforms {
		if plat == known {
			return true
		}
	}
	return false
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
	for _, plat := range packagePlatforms {
		if !validReleaseAsset(release.Version, plat, release.Assets[plat]) {
			return nil, fmt.Errorf("升级清单中的 %s 安装包无效", plat)
		}
	}
	for plat, asset := range release.Variants {
		if !isKnownVariantPlatform(plat) || !validReleaseAsset(release.Version, plat, asset) {
			return nil, fmt.Errorf("升级清单中的 %s 安装包无效", plat)
		}
	}
	for plat, asset := range release.Lite {
		if !isPlatform(plat) || !validAsset(ReleaseLiteName(release.Version, plat), asset) {
			return nil, fmt.Errorf("升级清单中的 %s 精简包无效", plat)
		}
	}
	for kernel, assets := range release.Kernels {
		if !isKernel(kernel) {
			return nil, fmt.Errorf("升级清单中有未知内核 %s", kernel)
		}
		for plat, asset := range assets {
			if !isPlatform(plat) || !validAsset(ReleaseKernelName(release.Version, kernel, plat), asset) {
				return nil, fmt.Errorf("升级清单中的 %s 内核（%s）无效", kernel, plat)
			}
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
	release := UpdateRelease{
		Version:  version,
		Assets:   make(map[string]ReleaseAsset),
		Variants: make(map[string]ReleaseAsset),
	}
	for _, plat := range packagePlatforms {
		name := ReleasePackageName(version, plat)
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		release.Assets[plat] = ReleaseAsset{name, info.Size(), platform.FileSHA256(path)}
	}
	for _, plat := range variantPlatforms {
		name := ReleasePackageName(version, plat)
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		release.Variants[plat] = ReleaseAsset{name, info.Size(), platform.FileSHA256(path)}
	}
	asset := func(name string) (ReleaseAsset, error) {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil {
			return ReleaseAsset{}, err
		}
		return ReleaseAsset{name, info.Size(), platform.FileSHA256(path)}, nil
	}
	release.Lite = make(map[string]ReleaseAsset)
	release.Kernels = make(map[string]map[string]ReleaseAsset)
	for _, plat := range allPlatforms() {
		var err error
		if release.Lite[plat], err = asset(ReleaseLiteName(version, plat)); err != nil {
			return err
		}
		for _, kernel := range Kernels {
			if release.Kernels[kernel] == nil {
				release.Kernels[kernel] = make(map[string]ReleaseAsset)
			}
			if release.Kernels[kernel][plat], err = asset(ReleaseKernelName(version, kernel, plat)); err != nil {
				return err
			}
		}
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

func validPackageTarget(arch, variant, libc string) bool {
	if (arch != "amd64" && arch != "arm64") || (libc != "glibc" && libc != "musl") {
		return false
	}
	return variant == "" || (variant == "v3" && arch == "amd64")
}

func validPackageRelPath(rel string) bool {
	if rel == "" || rel == "." || rel == packageSignatureName || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") {
		return false
	}
	clean := path.Clean(rel)
	return clean == rel && clean != ".." && !strings.HasPrefix(clean, "../")
}

func SignPackageDir(dir, version, arch, libc string, key ed25519.PrivateKey) error {
	return SignPackageDirWithVariant(dir, version, arch, "", libc, key)
}

func SignPackageDirWithVariant(dir, version, arch, variant, libc string, key ed25519.PrivateKey) error {
	if !ReleaseVersion.MatchString(version) {
		return fmt.Errorf("版本必须是 X.Y.Z")
	}
	if !validPackageTarget(arch, variant, libc) {
		return fmt.Errorf("无效的架构、变体或 libc：%s/%s/%s", arch, variant, libc)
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
	payload, err := json.Marshal(SignedPackage{Version: version, Arch: arch, Variant: variant, Libc: libc, Files: files})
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
		!validPackageTarget(pkg.Arch, pkg.Variant, pkg.Libc) || len(pkg.Files) == 0 {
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
		(command == "sign-package" && len(args) != 5 && len(args) != 6) {
		return fmt.Errorf("usage: update-public-key KEY | sign-update KEY DIST VERSION | sign-package KEY PKG_DIR VERSION ARCH LIBC [VARIANT]")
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
		variant := ""
		if len(args) == 6 {
			variant = args[5]
		}
		return SignPackageDirWithVariant(args[1], args[2], args[3], variant, args[4], key)
	default:
		return fmt.Errorf("unknown signing command %s", command)
	}
}

// SetUpdatePublicKey initializes the embedded release verification key.
func SetUpdatePublicKey(key string) { updatePublicKey = key }

// UpdatePublicKey returns the configured base64 public key.
func UpdatePublicKey() string { return updatePublicKey }
