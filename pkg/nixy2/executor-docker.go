package nixy2

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/nxtcoder17/fastlog"
	"github.com/nxtcoder17/nixy/internal/app"
	fn "github.com/nxtcoder17/nixy/pkg/functions"
)

type DockerModeConfig struct {
	Ports []string `yaml:"ports,omitempty"`

	// Platform selects the container platform; unset uses Docker's default.
	Platform *string `yaml:"platform,omitempty"`
}

type DockerExecutor struct {
	NixStoreDockerVolume string
	HomeDirDockerVolume  string

	Mounts   []NixyMount
	Env      map[string]string
	Ports    []containerPort
	Platform *string
}

type containerPort struct {
	HostPort      string
	ContainerPort string
}

const AttrReadOnly = "ro"
const AttrSharedVolume = "z"

// dockerProjectLabel tags containers with the directory holding nixy.yml, so
// lifecycle commands never have to re-read the project config.
const dockerProjectLabel = "nixy.project"

func (n *Nixy) NewDockerExecutor(appCtx *app.Context) *DockerExecutor {
	d := &DockerExecutor{
		NixStoreDockerVolume: "nixy-nix-store",
		HomeDirDockerVolume:  "nixy-user-home",
		Mounts:               n.Mounts,
		Env:                  fn.MapMerge(n.Env, commonExecutorEnv(appCtx)),
		Platform:             n.DockerModeConfig.Platform,
	}

	for _, v := range n.DockerModeConfig.Ports {
		sp := strings.Split(v, ":")
		if len(sp) > 2 {
			continue
		}
		if len(sp) == 1 {
			d.Ports = append(d.Ports, containerPort{HostPort: sp[0], ContainerPort: sp[0]})
		}
		if len(sp) == 2 {
			d.Ports = append(d.Ports, containerPort{HostPort: sp[0], ContainerPort: sp[1]})
		}
	}

	fastlog.Debug("docker executor", "ports", d.Ports, "n.dockerModeConfig", n.DockerModeConfig)

	return d
}

func (d *DockerExecutor) platform() string {
	if d.Platform == nil {
		return ""
	}

	return strings.TrimSpace(*d.Platform)
}

func (d *DockerExecutor) containerName(appCtx *app.Context) string {
	key := appCtx.PWD
	if platform := d.platform(); platform != "" {
		key += "|platform=" + platform
	}

	return fmt.Sprintf("nixy-%x", sha256.Sum256([]byte(key)))[:17]
}

func projectDir(appCtx *app.Context) string {
	if appCtx.NixyFileDir != "" {
		return appCtx.NixyFileDir
	}

	return appCtx.PWD
}

// StopDockerProject stops every nixy container started for appCtx's project.
func StopDockerProject(appCtx *app.Context) error {
	project := projectDir(appCtx)

	out, err := exec.CommandContext(appCtx.Context, "docker", "ps", "-q", "--filter", "label="+dockerProjectLabel+"="+project).Output()
	if err != nil {
		return fmt.Errorf("failed to list nixy containers: %w", err)
	}

	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		fastlog.Info("No running nixy containers for this project", "project", project)
		return nil
	}

	fastlog.Info("Stopping nixy containers...", "project", project, "count", len(ids))

	cmd := exec.CommandContext(appCtx.Context, "docker", append([]string{"stop"}, ids...)...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (d *DockerExecutor) createNixVolume(appCtx *app.Context) error {
	for _, volume := range []string{d.NixStoreDockerVolume, d.HomeDirDockerVolume} {
		if err := exec.CommandContext(appCtx.Context, "docker", "volume", "inspect", volume).Run(); err != nil {
			if err := exec.CommandContext(appCtx.Context, "docker", "volume", "create", volume).Run(); err != nil {
				return err
			}
		}
	}

	uid := os.Getuid()
	gid := os.Getgid()

	// docker only seeds an EMPTY volume from the image at mount time. An
	// existing volume (created by an older runtime image) masks the image's
	// /nix store, so the image's /bin symlinks into the store would dangle.
	// So the init container always runs: with the volume mounted at /nix-vol
	// the image's own store at /nix stays visible, and the volume is brought
	// in sync with it whenever its recorded runtime doesn't match the image.
	initScript := fmt.Sprintf(`
set -eu

runtime="$(readlink -f "$(command -v nix)" 2>/dev/null || echo none)"
stored="$(cat /nix-vol/.nixy-runtime 2>/dev/null || true)"

if [ "$runtime" != "$stored" ]; then
  mkdir -p /nix-vol/store /nix-vol/var/nix
  # store paths are immutable, so merging with an older volume is safe
  cp -a /nix/store/. /nix-vol/store/
  echo "$runtime" > /nix-vol/.nixy-runtime
  chown -R %d:%d /nix-vol
fi

# keep the store dirs writable for the executor's --user uid:gid
chown %d:%d /nix-vol /nix-vol/store /nix-vol/var /nix-vol/var/nix

mkdir -p /home/nixy/.config/nix
if [ ! -f /home/nixy/.config/nix/nix.conf ]; then
  echo "experimental-features = nix-command flakes" > /home/nixy/.config/nix/nix.conf
fi
chown -R %d:%d /home
`, uid, gid, uid, gid, uid, gid)

	dockerArgs := []string{
		"run", "--rm",
		"--user", "0:0",
	}
	if platform := d.platform(); platform != "" {
		dockerArgs = append(dockerArgs, "--platform", platform)
	}
	dockerArgs = append(dockerArgs,
		"-v", d.HomeDirDockerVolume+":"+"/home:z",
		"-v", d.NixStoreDockerVolume+":"+"/nix-vol:z",
		appCtx.NixyDockerModeImage,
		"sh", "-c", initScript,
	)

	out, err := exec.CommandContext(appCtx.Context, "docker", dockerArgs...).CombinedOutput()

	fastlog.Debug("create volume output", "text", string(out))
	if err != nil {
		fastlog.Debug("create volume output", "text", string(out), "err", err)
		return err
	}

	return nil
}

func (d *DockerExecutor) Exec(appCtx *app.Context, cmd string, args ...string) (*exec.Cmd, error) {
	addMount := func(src, dest string, flags ...string) string {
		if len(flags) > 0 {
			return fmt.Sprintf("%s:%s:%s", src, dest, strings.Join(flags, ","))
		}
		return src + ":" + dest
	}

	if err := d.createNixVolume(appCtx); err != nil {
		fastlog.Debug("failed to create docker NIX volume", "err", err)
		return nil, err
	}

	dockerCmd := "docker"
	containerUsername := "nixy"
	containerHome := "/home/" + containerUsername
	platform := d.platform()

	// Unique container name for the workspace and selected platform
	containerName := d.containerName(appCtx)

	// Check if the container is already running
	isRunning := false
	inspectCmd := exec.CommandContext(appCtx.Context, "docker", "inspect", "--format", "{{.State.Running}}", containerName)
	if out, err := inspectCmd.Output(); err == nil {
		if strings.TrimSpace(string(out)) == "true" {
			isRunning = true
		}
	}

	if isRunning {
		// Use docker exec to attach to the existing running container
		dockerArgs := []string{
			"exec",
			"-it",
			"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
			"-e", "HOME=" + containerHome,
			// "-e", "NIX_CONFIG=ignored-acls = security.csm security.selinux system.nfs4_acl com.apple.provenance com.apple.quarantine com.apple.macl com.apple.metadata:kMDItemWhereFroms com.apple.metadata:_kMDItemUserTags com.apple.FinderInfo com.apple.lastuseddate#PS",
		}

		for k, v := range d.Env {
			dockerArgs = append(dockerArgs, "-e", k+"="+v)
		}

		dockerArgs = append(dockerArgs, containerName, cmd)
		dockerArgs = append(dockerArgs, args...)

		fastlog.Debug("Docker Exec Command Ready", "docker.args", dockerArgs)
		return exec.CommandContext(appCtx.Context, dockerCmd, dockerArgs...), nil
	}

	// Clean up any stopped container with the same name
	_ = exec.CommandContext(appCtx.Context, "docker", "rm", "-f", containerName).Run()

	// Build the docker run command to start the container
	dockerArgs := []string{
		"run",
		"--security-opt",
		"seccomp=unconfined",
		"--name", containerName,
		"--hostname", "nixy",
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"--label", dockerProjectLabel + "=" + projectDir(appCtx),

		"-v", addMount(d.NixStoreDockerVolume, "/nix", "z"),
		"-v", addMount(d.HomeDirDockerVolume, "/home", "z"),
		"-e", "HOME=" + containerHome,

		"-v", addMount(appCtx.PWD, appCtx.PWD, "z"),

		// Project Directory is also aliased at /workspace for easier access
		"-v", addMount(appCtx.PWD, "/workspace", "z"),
	}

	// a worktree's .git file points at the shared git dir by absolute path, so
	// the mount keeps the host layout instead of aliasing it
	if parent, ok := GetGitWorktreesParentDir(appCtx); ok && !isSameOrUnder(parent, appCtx.PWD) {
		dockerArgs = append(dockerArgs, "-v", addMount(parent, parent, "z"))
	}

	dockerArgs = append(dockerArgs,
		"-e", "NIX_CONFIG=ignored-acls = security.csm security.selinux system.nfs4_acl com.apple.provenance com.apple.quarantine com.apple.macl com.apple.metadata:kMDItemWhereFroms com.apple.metadata:_kMDItemUserTags com.apple.FinderInfo com.apple.lastuseddate#PS",

		"-v", addMount(appCtx.NixyExecutableBinPath, "/bin/nixy", "ro", "z"),
	)

	if platform != "" {
		dockerArgs = append(dockerArgs, "--platform", platform)
	}

	for _, p := range d.Ports {
		dockerArgs = append(dockerArgs, "-p", p.HostPort+":"+p.ContainerPort)
	}

	nixyShellEnvExpander := func(key string) string {
		switch key {
		case "HOME":
			return containerHome
		default:
			return d.Env[key]
		}
	}

	for _, mount := range d.Mounts {
		attrs := []string{AttrSharedVolume}
		if mount.ReadOnly {
			attrs = append(attrs, AttrReadOnly)
		}

		dockerArgs = append(dockerArgs, "-v", addMount(os.ExpandEnv(mount.Source), os.Expand(mount.Destination, nixyShellEnvExpander), attrs...))
	}

	for k, v := range d.Env {
		dockerArgs = append(dockerArgs, "-e", k+"="+v)
	}

	dockerArgs = append(dockerArgs, "--rm", "-it", appCtx.NixyDockerModeImage)
	// dockerArgs = append(dockerArgs, "--rm", "-it", "nixos/nix:latest")
	dockerArgs = append(dockerArgs, cmd)
	dockerArgs = append(dockerArgs, args...)

	fastlog.Debug("Docker Command Ready", "docker.args", dockerArgs)
	return exec.CommandContext(appCtx.Context, dockerCmd, dockerArgs...), nil
}
