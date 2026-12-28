package migrate_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// repository is an application's, whose migrations are in db/migrations.
type repository struct {
	t   *testing.T
	dir string
}

func newRepository(t *testing.T) repository {
	t.Helper()
	r := repository{t, t.TempDir()}
	r.git("init", "-q", "-b", "main")
	return r
}

func (r repository) git(args ...string) string {
	r.t.Helper()
	args = append([]string{
		"-C", r.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid",
		"-c", "commit.gpgsign=false",
	}, args...)
	out, err := exec.CommandContext(r.t.Context(), "git", args...).CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r repository) write(name, sql string) {
	r.t.Helper()
	r.writeFile(name, up+sql+"\n")
}

func (r repository) writeFile(name, content string) {
	r.t.Helper()
	path := filepath.Join(r.dir, "db/migrations", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r repository) commit() string {
	r.t.Helper()
	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", "x")
	return r.git("rev-parse", "HEAD")
}

func (r repository) check(base, directory string, roles ...string) (string, bool) {
	r.t.Helper()
	args := append([]string{r.dir, directory, base, "app_owner"}, roles...)
	out, err := exec.CommandContext(r.t.Context(), "./check.sh", args...).CombinedOutput()
	return string(out), err == nil
}

const table = "CREATE TABLE a(i bigint);"

func TestCheck(t *testing.T) {
	for name, c := range map[string]struct {
		// change is what the pull request does to a repository that released
		// 0001_a.
		change func(r repository)
		// says is in the output, and a reason to refuse unless passes.
		says   string
		passes bool
	}{
		"nothing new": {func(repository) {}, "unchanged; 0 new", true},
		"a new table": {func(r repository) { r.write("0002_b.sql", "CREATE TABLE b(i bigint);") }, "applied 0002_b", true},
		"a new right": {func(r repository) { r.write("0002_b.sql", "GRANT SELECT ON a TO app_reader;") }, "applied 0002_b", true},
		"a right for a role that is missing": {func(r repository) {
			r.write("0002_b.sql", "GRANT SELECT ON a TO app_writer;")
		}, `role "app_writer" does not exist`, false},
		"an edit": {func(r repository) { r.write("0001_a.sql", table+" ") }, "changed, renamed or deleted: 0001_a.sql", false},
		"a new name": {func(r repository) {
			r.git("mv", "db/migrations/0001_a.sql", "db/migrations/0001_z.sql")
		}, "changed, renamed or deleted: 0001_a.sql", false},
		"a risky change": {func(r repository) { r.write("0002_b.sql", "ALTER TABLE a DROP COLUMN i;") }, "ban-drop-column", false},
		"a risky change, explained": {func(r repository) {
			r.write("0002_b.sql", "-- squawk-ignore ban-drop-column\nALTER TABLE a DROP COLUMN i;")
		}, "All checks passed", true},
		"SQL that doesn't run": {func(r repository) { r.write("0002_b.sql", "INSERT INTO missing VALUES (1);") }, `"missing" does not exist`, false},
		"a gap":                {func(r repository) { r.write("0003_c.sql", "CREATE TABLE c(i bigint);") }, "0003_c.sql is not number 2", false},
		"a commit in it":       {func(r repository) { r.write("0002_b.sql", "CREATE TABLE b(i bigint);\nCOMMIT;") }, "ends its transaction", false},
		"a Go file":            {func(r repository) { r.writeFile("embed.go", "package migrations\n") }, "embed.go: a migration is SQL", false},
		"a link with the same text": {func(r repository) {
			path := filepath.Join(r.dir, "db/migrations/0001_a.sql")
			content, err := os.ReadFile(path)
			if err != nil {
				r.t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				r.t.Fatal(err)
			}
			if err := os.Symlink(string(content), path); err != nil {
				r.t.Fatal(err)
			}
		}, "0001_a.sql is not a plain file", false},
		"a badly named file": {func(r repository) { r.write("0002_B.SQL", "CREATE TABLE b(i bigint);") }, "0002_B.SQL", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRepository(t)
			r.write("0001_a.sql", table)
			base := r.commit()
			c.change(r)
			r.commit()
			out, passed := r.check(base, "db/migrations", "app_reader")
			if passed != c.passes || !strings.Contains(out, c.says) {
				t.Errorf("passed: %v, want %v and %q in:\n%s", passed, c.passes, c.says, out)
			}
		})
	}
}

// The files are those of the commits, whatever the checkout holds, and a
// directory that isn't there can't pass as one without changes.
func TestCheckLooksInTheRightPlace(t *testing.T) {
	t.Parallel()
	r := newRepository(t)
	empty := r.commit()
	r.write("0001_a.sql", table)
	head := r.commit()
	if out, passed := r.check(empty, "db/migrations/"); !passed || !strings.Contains(out, "unchanged; 1 new") {
		t.Errorf("the first migrations: %v\n%s", passed, out)
	}
	if out, passed := r.check(empty, "migrations"); passed || !strings.Contains(out, "no SQL files in migrations") {
		t.Errorf("a wrong directory: %v\n%s", passed, out)
	}

	r.git("switch", "-q", "--orphan", "other")
	elsewhere := r.commit()
	r.git("switch", "-q", "main")
	if out, passed := r.check(elsewhere, "db/migrations"); passed || !strings.Contains(out, "does not contain") {
		t.Errorf("another history: %v\n%s", passed, out)
	}

	shallow := repository{t, filepath.Join(t.TempDir(), "clone")}
	r.write("0002_b.sql", "CREATE TABLE b(i bigint);")
	r.commit()
	r.git("clone", "-q", "--depth", "1", "file://"+r.dir, shallow.dir)
	if out, passed := shallow.check(head, "db/migrations"); passed {
		t.Errorf("a clone without the base passed:\n%s", out)
	}
}

// The README's files pass the check, one after the other.
func TestCheckAcceptsTheReadme(t *testing.T) {
	t.Parallel()
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	r := newRepository(t)
	base := r.commit()
	count := 0
	for _, block := range strings.Split(string(readme), "```sql\n")[1:] {
		sql, _, _ := strings.Cut(block, "```")
		if !strings.Contains(sql, "-- +goose Up") {
			continue
		}
		count++
		r.writeFile(fmt.Sprintf("%04d_example.sql", count), sql)
	}
	r.commit()
	if out, passed := r.check(base, "db/migrations"); !passed || count != 2 {
		t.Errorf("%d examples, passed: %v\n%s", count, passed, out)
	}
}
