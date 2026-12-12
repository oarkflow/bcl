package bcl

import (
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSignedReleaseBundleRoundTripAndTamperRejection(t *testing.T) {
	dir := t.TempDir()
	projectDir := filepath.Join(dir, "project")
	project, err := InitProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(dir, "release.key")
	public := filepath.Join(dir, "release.pub")
	if err := GenerateReleaseSigningKeyPair(private, public); err != nil {
		t.Fatal(err)
	}
	privateKey, err := ReadReleasePrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	publicKey, err := ReadReleasePublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := BuildSignedReleaseBundle(project.Root, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifySignedReleaseBundle(bundle, []ed25519.PublicKey{publicKey}); err != nil {
		t.Fatalf("verify bundle: %v", err)
	}
	bundlePath := filepath.Join(dir, "bundle.json")
	if err := WriteSignedReleaseBundle(bundlePath, bundle); err != nil {
		t.Fatal(err)
	}
	loaded, err := ReadSignedReleaseBundle(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "unpacked")
	if err := ExtractSignedReleaseBundle(loaded, []ed25519.PublicKey{publicKey}, target); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(target, ProjectManifestName)); err != nil {
		t.Fatalf("project manifest not extracted: %v", err)
	}

	tampered := *bundle
	tampered.Files = append([]ReleaseBundleFile(nil), bundle.Files...)
	tampered.Files[0].Content += "\n# tampered"
	if err := VerifySignedReleaseBundle(&tampered, []ed25519.PublicKey{publicKey}); err == nil {
		t.Fatal("tampered content verified")
	}
	otherPublic, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifySignedReleaseBundle(bundle, []ed25519.PublicKey{otherPublic}); err == nil || !strings.Contains(err.Error(), "not trusted") {
		t.Fatalf("untrusted signer error = %v", err)
	}
}

func TestSignedReleaseBundleRejectsTraversalAndNonCanonicalPaths(t *testing.T) {
	for _, path := range []string{"../escape", "/absolute", "dir/../file.bcl", "dir\\file.bcl"} {
		if err := validateReleaseBundlePath(path); err == nil {
			t.Errorf("accepted unsafe path %q", path)
		}
	}
}
