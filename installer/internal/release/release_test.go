package release

import (
	"atom-installer/internal/testutil"
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func answerSOCKS(listener net.Listener) error {
	conn, err := listener.Accept()
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	reader := bufio.NewReader(conn)
	var greeting [3]byte
	if _, err := io.ReadFull(reader, greeting[:]); err != nil {
		return err
	}
	if greeting != [3]byte{5, 1, 0} {
		return fmt.Errorf("unexpected greeting %v", greeting)
	}
	if _, err := conn.Write([]byte{5, 0}); err != nil {
		return err
	}
	var request [5]byte
	if _, err := io.ReadFull(reader, request[:]); err != nil {
		return err
	}
	if request[3] != 3 {
		return fmt.Errorf("SOCKS did not forward a domain: %v", request)
	}
	address := make([]byte, int(request[4])+2)
	if _, err := io.ReadFull(reader, address); err != nil {
		return err
	}
	if string(address[:len(address)-2]) != "release.invalid" {
		return fmt.Errorf("unexpected SOCKS target %q", address)
	}
	if _, err := conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 80}); err != nil {
		return err
	}
	r, err := http.ReadRequest(reader)
	if err != nil || r.URL.Path != "/asset" {
		return fmt.Errorf("unexpected proxied request: %v %v", r, err)
	}
	_, err = io.WriteString(conn, "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 12\r\n\r\nmock release")
	return err
}

func TestSignedAtomRelease(t *testing.T) {
	dir := t.TempDir()
	version := "1.2.3"
	for _, platform := range append(append([]string{}, packagePlatforms...), variantPlatforms...) {
		path := filepath.Join(dir, ReleasePackageName(version, platform))
		if err := os.WriteFile(path, []byte(platform), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := SignUpdateRelease(dir, version, key); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, UpdateManifestName))
	if err != nil {
		t.Fatal(err)
	}
	release, err := VerifyRelease(raw, public)
	if err != nil {
		t.Fatal(err)
	}
	for _, arch := range []string{"amd64", "arm64"} {
		for _, distro := range []string{"debian", "ubuntu", "alpine"} {
			platform, err := UpdatePlatform(arch, distro)
			want := arch
			if distro == "alpine" {
				want += "-musl"
			}
			if err != nil || platform != want || release.Assets[platform].Size != int64(len(want)) {
				t.Fatalf("%s/%s: %s %v", arch, distro, platform, err)
			}
		}
	}
	// ResolveUpdateAsset selects v3 on amd64 when CPU supports v3, otherwise falls back to baseline.
	for _, tc := range []struct {
		arch, distro string
		v3           bool
		wantPlat     string
		wantVariant  string
		wantLibc     string
	}{
		{"amd64", "debian", true, "amd64-v3", "v3", "glibc"},
		{"amd64", "ubuntu", true, "amd64-v3", "v3", "glibc"},
		{"amd64", "alpine", true, "amd64-v3-musl", "v3", "musl"},
		{"amd64", "debian", false, "amd64", "", "glibc"},
		{"amd64", "alpine", false, "amd64-musl", "", "musl"},
		{"arm64", "debian", true, "arm64", "", "glibc"},
		{"arm64", "alpine", true, "arm64-musl", "", "musl"},
	} {
		asset, variant, libc, err := ResolveUpdateAsset(release, tc.arch, tc.distro, tc.v3)
		if err != nil || asset.Name != ReleasePackageName(version, tc.wantPlat) || variant != tc.wantVariant || libc != tc.wantLibc {
			t.Fatalf("%+v: got (%+v, %q, %q, %v)", tc, asset, variant, libc, err)
		}
	}
	// Legacy v0.4.5 compatibility: unmarshaling Payload into a 4-asset struct ignores Variants.
	var signed SignedRelease
	if err := json.Unmarshal(raw, &signed); err != nil {
		t.Fatal(err)
	}
	var legacy struct {
		Version string                  `json:"version"`
		Assets  map[string]ReleaseAsset `json:"assets"`
	}
	if err := json.Unmarshal(signed.Payload, &legacy); err != nil || legacy.Version != version || len(legacy.Assets) != 4 {
		t.Fatalf("legacy compatibility broken: %+v err=%v", legacy, err)
	}
	// Legacy manifest without Variants still verifies and falls back cleanly to baseline amd64.
	legacyPayload, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	legacyRaw, err := json.Marshal(SignedRelease{Payload: legacyPayload, Signature: ed25519.Sign(key, legacyPayload)})
	if err != nil {
		t.Fatal(err)
	}
	legacyRel, err := VerifyRelease(legacyRaw, public)
	if err != nil {
		t.Fatalf("verify legacy manifest: %v", err)
	}
	if asset, variant, libc, err := ResolveUpdateAsset(legacyRel, "amd64", "debian", true); err != nil || asset.Name != ReleasePackageName(version, "amd64") || variant != "" || libc != "glibc" {
		t.Fatalf("legacy fallback: got (%+v, %q, %q, %v)", asset, variant, libc, err)
	}

	signed.Payload = bytes.Replace(signed.Payload, []byte("1.2.3"), []byte("9.9.9"), 1)
	modified, err := json.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyRelease(modified, public); err == nil {
		t.Fatal("accepted tampered manifest")
	}
}

func TestVerifiedPackageLeavesNoBadFile(t *testing.T) {
	data := "atom candidate"
	asset := ReleaseAsset{Size: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}
	target := filepath.Join(t.TempDir(), "asset.tar.gz")
	for _, invalid := range []string{"short", data + " extra", strings.Repeat("a", len(data))} {
		err := StoreUpdatePackage(target, asset, strings.NewReader(invalid))
		if _, statErr := os.Stat(target); err == nil || !os.IsNotExist(statErr) {
			t.Fatalf("corrupt file result: %v; stat %v", err, statErr)
		}
	}
	if err := StoreUpdatePackage(target, asset, strings.NewReader(data)); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateSourceFallbackOrder(t *testing.T) {
	sources := UpdateSources(18762)
	var used []string
	err := TrySources(sources, &testutil.RecLogger{}, func(current string) { used = append(used, current) }, func(source DownloadSource) error {
		if source.Prefix == UpdateMirrors[0] {
			return nil
		}
		return fmt.Errorf("offline or invalid package")
	})
	want := []string{"本机 mixed · 127.0.0.1:18762", "GitHub 直连", "gh-proxy.com"}
	if err != nil || !reflect.DeepEqual(used, want) {
		t.Fatalf("got %v (%v), want %v", used, err, want)
	}
}

func TestMixedSourceUsesSOCKSRemoteResolution(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	proxyResult := make(chan error, 1)
	go func() { proxyResult <- answerSOCKS(listener) }()
	port := listener.Addr().(*net.TCPAddr).Port
	err = UpdateSources(port)[0].Fetch("http://release.invalid/asset", 2*time.Second, func(r io.Reader) error {
		body, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		if string(body) != "mock release" {
			return fmt.Errorf("unexpected body %q", body)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-proxyResult; err != nil {
		t.Fatal(err)
	}
}

func TestSignedPackageDirVerification(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for rel, content := range map[string]string{
		"manifest.json":      `{"version":"1.2.3","arch":"amd64","libc":"glibc"}`,
		"bin/atom-installer": "installer",
		"bin/atomdns":        "atomdns",
		"config/config.yaml": "port: 80\n",
		"install.sh":         "#!/usr/bin/env bash\n",
	} {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := SignPackageDir(dir, "1.2.3", "amd64", "glibc", priv); err != nil {
		t.Fatal(err)
	}
	got, err := VerifyPackageDir(dir, pub)
	if err != nil || got.Version != "1.2.3" || got.Arch != "amd64" || got.Libc != "glibc" {
		t.Fatalf("verify valid package: %+v %v", got, err)
	}

	// Extra unsigned file must be rejected.
	extra := filepath.Join(dir, "evil.sh")
	if err := os.WriteFile(extra, []byte("evil"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyPackageDir(dir, pub); err == nil {
		t.Fatal("accepted package with extra unsigned file")
	}
	_ = os.Remove(extra)

	// Tampered file must be rejected.
	if err := os.WriteFile(filepath.Join(dir, "bin", "atomdns"), []byte("tampered"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyPackageDir(dir, pub); err == nil {
		t.Fatal("accepted package with tampered binary")
	}

	// Wrong public key must be rejected.
	otherPub, _, _ := ed25519.GenerateKey(rand.Reader)
	if err := os.WriteFile(filepath.Join(dir, "bin", "atomdns"), []byte("atomdns"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyPackageDir(dir, otherPub); err == nil {
		t.Fatal("accepted package with wrong public key")
	}

	// amd64 v3 variant signing and verification.
	if err := SignPackageDirWithVariant(dir, "1.2.3", "amd64", "v3", "glibc", priv); err != nil {
		t.Fatal(err)
	}
	gotV3, err := VerifyPackageDir(dir, pub)
	if err != nil || gotV3.Arch != "amd64" || gotV3.Variant != "v3" || gotV3.Libc != "glibc" {
		t.Fatalf("verify v3 package: %+v %v", gotV3, err)
	}
	if err := SignPackageDirWithVariant(dir, "1.2.3", "arm64", "v3", "glibc", priv); err == nil {
		t.Fatal("accepted invalid arm64/v3 target")
	}
}
