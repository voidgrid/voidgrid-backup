package engine

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kopia/kopia/repo/maintenance"

	"github.com/voidgrid/voidgrid-backup/internal/repocfg"
	"github.com/voidgrid/voidgrid-backup/internal/s3test"
)

func classRepo(s *s3test.Server, class string) Repo {
	return Repo{ID: "r", Password: "pw", Config: repocfg.Config{Kind: repocfg.KindS3, S3: &repocfg.S3{Endpoint: s.Endpoint, Bucket: "bucket", Prefix: "x/",
		Region: "us-east-1", AccessKeyID: "id", SecretAccessKey: "secret", Insecure: true, DataClass: class}}}
}

// inClass counts the data packs in a class, and fails for anything else there.
func inClass(t *testing.T, s *s3test.Server, class string) (in, packs int) {
	t.Helper()
	for k, c := range s.Classes() {
		pack := strings.HasPrefix(k, "x/p")
		if pack {
			packs++
		}
		if c == class {
			in++
			if !pack {
				t.Errorf("%s is in %s", k, c)
			}
		}
	}
	return in, packs
}

// Only data packs go to the class. Maintenance leaves them alone, but still
// deletes those nothing needs; without a class it rewrites small ones.
func TestMaintenanceDoesNotRewriteAClass(t *testing.T) {
	maintenanceDelays = maintenance.SafetyNone
	t.Cleanup(func() { maintenanceDelays = maintenance.SafetyFull })
	ctx := context.Background()
	for _, class := range []string{"", "STANDARD_IA"} {
		s := s3test.Start(t, s3test.MD5)
		e, r, src := newEngine(t, "h"), classRepo(s, class), t.TempDir()
		if res, err := e.Init(ctx, r); err != nil || !res.Created || res.DataClass != class {
			t.Fatalf("%+v %v", res, err)
		}
		if _, ok := s.Objects()["x/.storageconfig"]; ok != (class != "") {
			t.Fatalf("%q: a class file: %t", class, ok)
		}
		var gone string
		for i, name := range []string{"a", "b", "c", "d"} {
			before := s.Objects()
			dir := filepath.Join(src, name)
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			randomFile(t, filepath.Join(dir, "f"), 300_000)
			res, err := e.Backup(ctx, r, []string{dir}, nil, Retention{Latest: 5})
			if err != nil || res[0].Err != nil || len(res[0].Warnings) > 0 {
				t.Fatal(res, err)
			}
			for k := range s.Objects() {
				if _, had := before[k]; !had && i == 0 && strings.HasPrefix(k, "x/p") {
					gone = k
				}
			}
			if i == 0 {
				if gone == "" {
					t.Fatal("the first backup wrote no data pack")
				}
				if err := e.DeleteSnapshot(ctx, r, res[0].SnapshotID); err != nil {
					t.Fatal(err)
				}
			}
		}
		if class != "" {
			if in, packs := inClass(t, s, class); in == 0 || in != packs {
				t.Fatalf("%d of %d data packs are in %s", in, packs, class)
			}
		}
		reads := s.PackReads()
		fresh := newEngine(t, "h") // without a cache
		// Kopia counts in whole seconds, and dates a deletion at least one after
		// the data was written. Maintenance before that would keep the pack.
		time.Sleep(1100 * time.Millisecond)
		for i := range 3 {
			if i == 1 {
				s.Put("x/.storageconfig", nil) // what the settings say still counts
			}
			if ran, owner, err := fresh.Maintain(ctx, r); err != nil || !ran {
				t.Fatal(ran, owner, err)
			}
		}
		_, there := s.Objects()[gone]
		if there {
			t.Errorf("%q: a pack nothing needs is still there", class)
		}
		read := s.PackReads() - reads
		if class == "" && read == 0 {
			t.Error("without a class nothing was rewritten, so this test shows nothing")
		}
		if class != "" && read != 0 {
			t.Errorf("maintenance read %d data packs of the class", read)
		}
		if class != "" {
			if in, packs := inClass(t, s, class); in != packs || in < 3 {
				t.Errorf("after maintenance %d of %d data packs are in the class", in, packs)
			}
		}
		if _, _, err := fresh.Wipe(ctx, r); err != nil {
			t.Fatal(err)
		}
		if left := s.Objects(); len(left) != 0 {
			t.Errorf("%q: a wipe left %v", class, slices.Collect(maps.Keys(left)))
		}
	}
}

// A provider that does not apply the class leaves no repository and no files.
func TestClassIsTriedFirst(t *testing.T) {
	ctx := context.Background()
	as := func(class string, err error) func(string) (string, error) {
		return func(string) (string, error) { return class, err }
	}
	for name, tc := range map[string]struct {
		class  string
		f      func(string) (string, error)
		inStat bool
		want   string
	}{
		"ignored":      {"STANDARD_IA", as("STANDARD", nil), true, "in the class STANDARD instead"},
		"silent":       {"STANDARD_IA", as("", nil), false, "does not say"},
		"other":        {"STANDARD_IA", as("ONEZONE_IA", nil), true, "in the class ONEZONE_IA instead"},
		"refused":      {"STANDARD_IA", as("", errors.New("no such class")), true, "refused a test file"},
		"takes hours":  {"DEEP_ARCHIVE", nil, true, "requested back"},
		"by behaviour": {"SLOW", nil, true, "requested back"},
		"in listing":   {"STANDARD_IA", nil, false, ""},
		"in stat":      {"STANDARD_IA", nil, true, ""},
	} {
		s := s3test.Start(t, s3test.MD5)
		s.SetClass(tc.f, tc.inStat)
		s.SetArchive("SLOW")
		_, err := newEngine(t, "h").Init(ctx, classRepo(s, tc.class))
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			for k := range s.Objects() {
				if strings.Contains(k, "class-test") {
					t.Errorf("%s: %s was left behind", name, k)
				}
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
		if left := s.Objects(); len(left) != 0 {
			t.Errorf("%s: %d objects were left", name, len(left))
		}
	}
}

// A failure while creating the repository takes the class file away again.
func TestFailedInitLeavesNoClassFile(t *testing.T) {
	s := s3test.Start(t, s3test.MD5)
	r := classRepo(s, "GLACIER_IR")
	r.Config.ChunkKiB = 7 // no such chunk size
	if _, err := newEngine(t, "h").Init(context.Background(), r); err == nil {
		t.Skip("the size was accepted")
	}
	if left := s.Objects(); len(left) != 0 {
		t.Errorf("%d objects were left", len(left))
	}
}

func TestClassFileAlreadyThere(t *testing.T) {
	ctx := context.Background()
	s := s3test.Start(t, s3test.MD5)
	file := []byte(`{"blobOptions":[{"prefix":"p","storageClass":"ONEZONE_IA"}]}`)
	s.Put("x/.storageconfig", file)
	for _, class := range []string{"", "STANDARD_IA"} {
		if _, err := newEngine(t, "h").Init(ctx, classRepo(s, class)); err == nil || !strings.Contains(err.Error(), "ONEZONE_IA") {
			t.Errorf("%q: %v", class, err)
		}
		if got := s.Objects(); len(got) != 1 || string(got["x/.storageconfig"]) != string(file) {
			t.Fatalf("%q: the file was touched", class)
		}
	}
	if res, err := newEngine(t, "h").Init(ctx, classRepo(s, "ONEZONE_IA")); err != nil || !res.Created {
		t.Fatalf("the same class: %+v %v", res, err)
	}
	// A repository that exists keeps its class, whatever is asked for.
	for _, class := range []string{"", "STANDARD_IA"} {
		if res, err := newEngine(t, "h").Init(ctx, classRepo(s, class)); err != nil || res.Created || res.DataClass != "ONEZONE_IA" {
			t.Errorf("%q: %+v %v", class, res, err)
		}
	}
	s.Put("x/.storageconfig", []byte(`{"blobOptions":[{"prefix":"p","storageClass":"GLACIER"}]}`))
	if _, err := newEngine(t, "h").Init(ctx, classRepo(s, "")); err == nil {
		t.Error("connected to a repository whose data takes hours to read")
	}
	s.Put("x/.storageconfig", []byte(`not json`))
	if _, _, err := newEngine(t, "h").Maintain(ctx, classRepo(s, "")); err == nil {
		t.Error("maintenance ran without knowing the class")
	}
}
