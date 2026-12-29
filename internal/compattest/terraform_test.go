//go:build compat

package compattest

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// terraformVersion is the CLI version the compatibility tests target
// (docs/reference/compat-matrix.md §0).
const terraformVersion = "1.17.1"

// terraformZipSHA256 pins the release archives. The values come from
// terraform_1.17.1_SHA256SUMS, whose OpenPGP signature was verified on
// 2026-11-22 against the HashiCorp Security key
// C874 011F 0AB4 0511 0D02 1055 3436 5D94 72D7 468F
// (docs/about/dependencies.md). Update them only in a reviewed change.
var terraformZipSHA256 = map[string]string{
	"linux_amd64": "4638628058e71a55212b1c563712eac03b902128f40740f3dc8174df12135061",
	"linux_arm64": "988e950a1c23058093b0e66ab2d5fb53fc18345ecfbd5871acf51dbac9325edd",
}

// maxTerraformSize bounds both the downloaded archive and the extracted
// binary.
const maxTerraformSize = 512 << 20

// installTerraform returns the path of a terraform binary extracted into
// dir. The release archive is cached under the user cache directory and
// its SHA-256 is checked on every run, so a modified cache is rejected.
func installTerraform(dir string) (string, error) {
	platform := runtime.GOOS + "_" + runtime.GOARCH
	want, ok := terraformZipSHA256[platform]
	if !ok {
		return "", fmt.Errorf("no pinned terraform archive for %s; the compatibility tests run on Linux only", platform)
	}
	name := fmt.Sprintf("terraform_%s_%s.zip", terraformVersion, platform)

	cacheRoot, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	cacheDir := filepath.Join(cacheRoot, "statecairn", "compattest")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return "", err
	}
	zipPath := filepath.Join(cacheDir, name)
	terraformZip = zipPath

	if err := checkSHA256(zipPath, want); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("cached %s: %w (delete it to download again)", zipPath, err)
		}
		url := fmt.Sprintf("https://releases.hashicorp.com/terraform/%s/%s", terraformVersion, name)
		if err := download(url, zipPath, want); err != nil {
			return "", err
		}
	}
	return extractTerraform(zipPath, dir)
}

func checkSHA256(path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, maxTerraformSize+1)); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("SHA-256 mismatch: got %s, want %s", got, want)
	}
	return nil
}

// download writes url to dst only after its SHA-256 matches want.
func download(url, dst, want string) error {
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}

	tmp, err := os.CreateTemp(filepath.Dir(dst), "download-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, maxTerraformSize+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > maxTerraformSize {
		return fmt.Errorf("GET %s: archive larger than %d bytes", url, maxTerraformSize)
	}
	if err := checkSHA256(tmp.Name(), want); err != nil {
		return fmt.Errorf("GET %s: %w", url, err)
	}
	return os.Rename(tmp.Name(), dst)
}

// extractTerraform copies only the "terraform" entry of the archive.
func extractTerraform(zipPath, dir string) (string, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name != "terraform" {
			continue
		}
		if f.UncompressedSize64 > maxTerraformSize {
			return "", fmt.Errorf("%s: terraform entry too large", zipPath)
		}
		src, err := f.Open()
		if err != nil {
			return "", err
		}
		defer src.Close()
		dst := filepath.Join(dir, "terraform")
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
		if err != nil {
			return "", err
		}
		_, err = io.Copy(out, io.LimitReader(src, maxTerraformSize))
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return "", err
		}
		return dst, nil
	}
	return "", fmt.Errorf("%s: no terraform entry", zipPath)
}
