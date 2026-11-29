package nixy2

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nxtcoder17/nixy/internal/app"
)

func newDockerAppCtx(pwd string) *app.Context {
	return &app.Context{
		Context: context.Background(),
		Env: &app.Env{
			NixyMode:              app.DockerMode,
			NixyDockerModeImage:   "nixy-test",
			NixyExecutableBinPath: "/bin/nixy",
		},
		PWD: pwd,
	}
}

func dockerExecArgs(t *testing.T, appCtx *app.Context) []string {
	t.Helper()

	n := &Nixy{NixyYAML: &NixyYAML{}}

	cmd, err := n.NewDockerExecutor(appCtx).Exec(appCtx, "nix", "--version")
	if err != nil {
		t.Fatal(err)
	}

	return cmd.Args
}

func TestDockerExecutor_WorktreeMounts(t *testing.T) {
	tests := []struct {
		name      string
		worktrees string
		noGit     bool
		disabled  bool
		pwd       string
		wantExtra []string
	}{
		{
			name: "not a git repo adds no mount",
			pwd:  "/work/repo",
		},
		{
			name:  "git missing adds no mount",
			noGit: true,
			pwd:   "/work/repo",
		},
		{
			name:      "no worktrees adds no mount",
			worktrees: porcelain("/work/repo"),
			pwd:       "/work/repo",
		},
		{
			name:      "shared parent mounts once",
			worktrees: porcelain("/work/repo", "/work/trees/one", "/work/trees/two"),
			pwd:       "/work/repo",
			wantExtra: []string{"/work:/work:z"},
		},
		{
			name:      "worktree under pwd adds no mount",
			worktrees: porcelain("/work/repo", "/work/repo/trees/one"),
			pwd:       "/work/repo",
		},
		{
			name:      "bare repo with external worktree adds no mount",
			worktrees: porcelain("/repos/foo.git", "/work/foo/master"),
			pwd:       "/work/foo/master",
		},
		{
			name:      "common parent is home adds no mount",
			worktrees: porcelain("/home/dev/a", "/home/dev/b"),
			pwd:       "/home/dev/a",
		},
		{
			name:      "bare repo with internal worktree mounts repo dir",
			worktrees: porcelain("/srv/foo.git", "/srv/foo.git/master"),
			pwd:       "/srv/foo.git/master",
			wantExtra: []string{"/srv/foo.git:/srv/foo.git:z"},
		},
		{
			name:      "mounts disabled adds no mount",
			worktrees: porcelain("/work/repo", "/work/trees/one"),
			disabled:  true,
			pwd:       "/work/repo",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", "/home/dev")

			bins := map[string]string{"docker": dockerStub}
			if !tt.noGit {
				bins["git"] = fakeGit(tt.worktrees)
			}
			dir := stubs(t, bins)
			if tt.noGit {
				isolatedPath(t, dir)
			}

			appCtx := newDockerAppCtx(tt.pwd)
			appCtx.NixyDisableWorktreeMounts = tt.disabled

			got := volumeMounts(dockerExecArgs(t, appCtx))

			want := append([]string{
				"nixy-nix-store:/nix:z",
				"nixy-user-home:/home:z",
				tt.pwd + ":" + tt.pwd + ":z",
				tt.pwd + ":/workspace:z",
			}, tt.wantExtra...)
			want = append(want, "/bin/nixy:/bin/nixy:ro,z")

			if !slices.Equal(got, want) {
				t.Fatalf("mounts = %v, want %v", got, want)
			}
		})
	}
}

func TestDockerExecutor_PlatformFlag_AddsFlagOnlyWhenSet(t *testing.T) {
	platform := "linux/amd64"
	tests := []struct {
		name     string
		platform *string
		want     string
	}{
		{name: "unset"},
		{name: "configured", platform: &platform, want: platform},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubs(t, map[string]string{"docker": dockerStub})

			appCtx := newDockerAppCtx(t.TempDir())
			n := &Nixy{
				NixyYAML: &NixyYAML{
					DockerModeConfig: DockerModeConfig{Platform: tt.platform},
				},
			}

			cmd, err := n.NewDockerExecutor(appCtx).Exec(appCtx, "nix", "--version")
			if err != nil {
				t.Fatal(err)
			}

			idx := slices.Index(cmd.Args, "--platform")
			if tt.want == "" {
				if idx >= 0 {
					t.Fatalf("unexpected --platform in args: %v", cmd.Args)
				}
				return
			}
			if idx < 0 || idx+1 >= len(cmd.Args) || cmd.Args[idx+1] != tt.want {
				t.Fatalf("--platform %q missing from args: %v", tt.want, cmd.Args)
			}
		})
	}
}

const dockerLogStub = `#!/bin/sh
echo "$@" >> "$TEST_DOCKER_LOG"
if [ "$1" = "inspect" ]; then
  [ "$TEST_DOCKER_RUNNING" = "1" ] || exit 1
  echo true
  exit 0
fi
exit 0
`

func TestDockerExecutor_Stop(t *testing.T) {
	tests := []struct {
		name    string
		running bool
		want    []string
	}{
		{name: "container running stops it", running: true, want: []string{"inspect", "stop"}},
		{name: "no container is a no-op", running: false, want: []string{"inspect"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			appCtx := newDockerAppCtx("/work/repo")
			logPath := filepath.Join(t.TempDir(), "docker.log")

			stubs(t, map[string]string{"docker": dockerLogStub})
			t.Setenv("TEST_DOCKER_LOG", logPath)
			if tt.running {
				t.Setenv("TEST_DOCKER_RUNNING", "1")
			} else {
				t.Setenv("TEST_DOCKER_RUNNING", "0")
			}

			n := &Nixy{NixyYAML: &NixyYAML{}}
			d := n.NewDockerExecutor(appCtx)
			if err := d.Stop(appCtx); err != nil {
				t.Fatal(err)
			}

			b, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}

			lines := strings.Split(strings.TrimSpace(string(b)), "\n")
			if len(lines) != len(tt.want) {
				t.Fatalf("docker calls = %q, want %q", lines, tt.want)
			}

			name := d.containerName(appCtx)
			for i, line := range lines {
				if !strings.HasPrefix(line, tt.want[i]+" ") {
					t.Errorf("call %d = %q, want prefix %q", i, line, tt.want[i]+" ")
				}
				if !strings.HasSuffix(line, name) {
					t.Errorf("call %d = %q, want container %q", i, line, name)
				}
			}
		})
	}
}
