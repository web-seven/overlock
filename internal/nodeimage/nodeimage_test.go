package nodeimage

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	regv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
)

func TestOCIArchiveKeepsDigestAndNames(t *testing.T) {
	img, err := random.Image(1024, 2)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := img.Digest()
	rawManifest, _ := img.RawManifest()
	names := []string{"registry.overlock.svc.cluster.local/acme/provider:v1", "localhost:30100/acme/provider:v1"}

	archive, err := ociArchive(img, names)
	if err != nil {
		t.Fatalf("ociArchive() unexpected error: %v", err)
	}

	files := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(archive))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		files[h.Name] = data
	}

	if _, ok := files["oci-layout"]; !ok {
		t.Error("archive has no oci-layout file")
	}
	if got := files["blobs/sha256/"+digest.Hex]; !bytes.Equal(got, rawManifest) {
		t.Error("manifest blob differs from the registry manifest")
	}

	var index struct {
		Manifests []struct {
			Digest      string            `json:"digest"`
			Annotations map[string]string `json:"annotations"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(files["index.json"], &index); err != nil {
		t.Fatal(err)
	}
	if len(index.Manifests) != len(names) {
		t.Fatalf("index has %d manifests, want %d", len(index.Manifests), len(names))
	}
	for i, m := range index.Manifests {
		if m.Digest != digest.String() || m.Annotations[containerdNameAnnotation] != names[i] {
			t.Errorf("manifest %d = %s %v, want %s named %s", i, m.Digest, m.Annotations, digest, names[i])
		}
	}
}

func TestArchiveName(t *testing.T) {
	names := []string{"registry.local/acme/provider:v1", "localhost:30100/acme/provider:v1"}
	first := regv1.Hash{Algorithm: "sha256", Hex: strings.Repeat("a", 64)}
	second := regv1.Hash{Algorithm: "sha256", Hex: strings.Repeat("b", 64)}
	a := archiveName(names, first)
	if a != archiveName(names, first) {
		t.Error("archive name is not stable, reloading the same content would import it again")
	}
	if a == archiveName(names, second) {
		t.Error("new content of a tag shares the archive name, K3s would not import it if the size is the same")
	}
	if !strings.HasPrefix(archiveName(names, second), archivePrefix(names)) {
		t.Error("archive name does not start with the prefix of its names, earlier archives would not be removed")
	}
	if a == archiveName([]string{"registry.local/acme/provider:v2"}, first) {
		t.Error("different images share an archive name")
	}
	if VolumeName("dev") != "overlock-images-dev" {
		t.Errorf("VolumeName() = %q", VolumeName("dev"))
	}
}

func TestStaleArchives(t *testing.T) {
	files := []string{
		"overlock-aaaa-1111.tar",
		"overlock-aaaa-2222.tar",
		"overlock-aaaabbbb-3333.tar",
		"overlock-cccc-4444.tar",
		"bundled.tar",
	}
	got := staleArchives(files, "overlock-aaaa", "overlock-aaaa-2222.tar")
	if len(got) != 1 || got[0] != "overlock-aaaa-1111.tar" {
		t.Errorf("staleArchives() = %v, want [overlock-aaaa-1111.tar]", got)
	}
}

func TestFileArchiveHasModTime(t *testing.T) {
	data, err := fileArchive("a.tar", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	h, err := tar.NewReader(bytes.NewReader(data)).Next()
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(h.ModTime) > time.Minute {
		t.Errorf("archive modification time = %v, K3s would not re-import a reloaded image of the same size", h.ModTime)
	}
}
