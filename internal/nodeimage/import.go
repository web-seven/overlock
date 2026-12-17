package nodeimage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"strings"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/filters"
	docker "github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	regv1 "github.com/google/go-containerregistry/pkg/v1"
	"go.uber.org/zap"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/web-seven/overlock/api/v1alpha1"
	"github.com/web-seven/overlock/internal/bootstrap"
)

const (
	// ImagesDir is a sub-folder of the K3s agent images directory, where the
	// images volume is mounted. K3s imports image archives placed in the
	// images directory and its sub-folders into containerd while running, if
	// they exist when K3s starts. A sub-folder keeps loaded images apart from
	// the node's own archives (e.g. bundled images of the Overlock K3s image).
	ImagesDir = "/var/lib/rancher/k3s/agent/images/overlock"
	// volumePrefix and the Environment name form the name of the Docker
	// volume shared by the local nodes of an environment as ImagesDir.
	volumePrefix = "overlock-images-"
)

// VolumeName returns the name of the images volume of an environment. Node
// containers that mount it as ImagesDir receive the images loaded by the CLI.
func VolumeName(environment string) string {
	return volumePrefix + environment
}

// Import writes img, named names, into the images volume of the cluster's
// Environment, where K3s imports it into the containerd of every local node
// mounting the volume, so pods start without pulling it. Environments without
// such a volume (e.g. not created by the CLI and not configured with it) are
// skipped.
func Import(ctx context.Context, config *rest.Config, img regv1.Image, names []string, logger *zap.SugaredLogger) error {
	_, err := write(ctx, config, img, names, logger)
	return err
}

// Store writes img named ref into the images volume like Import, but requires
// the volume: with an image store, it is how packages reach the nodes.
func Store(ctx context.Context, config *rest.Config, img regv1.Image, ref string, logger *zap.SugaredLogger) error {
	volume, err := write(ctx, config, img, []string{ref}, logger)
	if err != nil {
		return err
	}
	if volume != "" {
		return fmt.Errorf("no running node container mounts volume %s at %s; recreate the environment with this version of the CLI or mount the volume", volume, ImagesDir)
	}
	return nil
}

// write writes the archive into the images volume. It returns the volume name
// when no container mounts it, and an empty name when the archive was written.
func write(ctx context.Context, config *rest.Config, img regv1.Image, names []string, logger *zap.SugaredLogger) (string, error) {
	environment, err := environmentName(ctx, config)
	if err != nil {
		return "", err
	}
	volume := VolumeName(environment)

	dockerClient, err := docker.NewClientWithOpts(docker.FromEnv, docker.WithAPIVersionNegotiation())
	if err != nil {
		return "", fmt.Errorf("failed to create Docker client: %w", err)
	}
	defer dockerClient.Close()

	container, dir, err := volumeContainer(ctx, dockerClient, volume)
	if err != nil {
		return "", err
	}
	if container == "" {
		logger.Debugf("No running container mounts volume %s, images are pulled from the registry", volume)
		return volume, nil
	}

	digest, err := img.Digest()
	if err != nil {
		return "", fmt.Errorf("failed to get image digest: %w", err)
	}
	archive, err := ociArchive(img, names)
	if err != nil {
		return "", err
	}
	fileName := archiveName(names, digest)
	file, err := fileArchive(fileName, archive)
	if err != nil {
		return "", err
	}
	if err := dockerClient.CopyToContainer(ctx, container, dir, bytes.NewReader(file), types.CopyToContainerOptions{}); err != nil {
		return "", fmt.Errorf("failed to write image archive to volume %s: %w", volume, err)
	}
	logger.Debugf("Wrote %s to volume %s", strings.Join(names, ", "), volume)

	// Archives of earlier content of the same names would tag them again
	// when K3s restarts and imports the whole directory.
	if err := removeArchives(ctx, dockerClient, container, dir, archivePrefix(names), fileName); err != nil {
		logger.Warnf("Could not remove earlier archives of %s: %v", strings.Join(names, ", "), err)
	}
	return "", nil
}

// archivePrefix returns the file name prefix shared by all archives of an
// image name.
func archivePrefix(names []string) string {
	sum := sha256.Sum256([]byte(strings.Join(names, ",")))
	return "overlock-" + hex.EncodeToString(sum[:])[:16]
}

// archiveName returns the file name of an image archive. K3s re-imports a
// changed archive only when both its size and modification time change, and
// archives of small packages often have the same size; a name per content
// digest makes K3s import new content as a new file, moving the tag.
func archiveName(names []string, digest regv1.Hash) string {
	return archivePrefix(names) + "-" + digest.Hex[:16] + ".tar"
}

// removeArchives removes the archives in dir of the container starting with
// prefix, except keep.
func removeArchives(ctx context.Context, dockerClient *docker.Client, container, dir, prefix, keep string) error {
	list, err := execInContainer(ctx, dockerClient, container, "ls", "-1", dir)
	if err != nil {
		return err
	}
	stale := staleArchives(strings.Fields(list), prefix, keep)
	if len(stale) == 0 {
		return nil
	}
	cmd := []string{"rm", "-f"}
	for _, name := range stale {
		cmd = append(cmd, path.Join(dir, name))
	}
	_, err = execInContainer(ctx, dockerClient, container, cmd...)
	return err
}

// staleArchives returns the files starting with prefix, except keep.
func staleArchives(files []string, prefix, keep string) []string {
	var stale []string
	for _, name := range files {
		if strings.HasPrefix(name, prefix+"-") && name != keep {
			stale = append(stale, name)
		}
	}
	return stale
}

// execInContainer runs cmd in the container and returns its standard output.
func execInContainer(ctx context.Context, dockerClient *docker.Client, container string, cmd ...string) (string, error) {
	exec, err := dockerClient.ContainerExecCreate(ctx, container, types.ExecConfig{
		Cmd:          cmd,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return "", fmt.Errorf("failed to create exec of %s: %w", cmd[0], err)
	}
	attach, err := dockerClient.ContainerExecAttach(ctx, exec.ID, types.ExecStartCheck{})
	if err != nil {
		return "", fmt.Errorf("failed to attach exec of %s: %w", cmd[0], err)
	}
	defer attach.Close()
	var stdout, stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, attach.Reader); err != nil {
		return "", fmt.Errorf("failed to read output of %s: %w", cmd[0], err)
	}
	inspect, err := dockerClient.ContainerExecInspect(ctx, exec.ID)
	if err != nil {
		return "", fmt.Errorf("failed to inspect exec of %s: %w", cmd[0], err)
	}
	if inspect.ExitCode != 0 {
		return "", fmt.Errorf("%s exited %d: %s", cmd[0], inspect.ExitCode, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// environmentName returns the name of the cluster's Environment.
func environmentName(ctx context.Context, config *rest.Config) (string, error) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{apiextensionsv1.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			return "", err
		}
	}
	c, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		return "", err
	}
	env, err := bootstrap.GetEnvironment(ctx, c)
	if err != nil {
		return "", err
	}
	return env.Name, nil
}

// volumeContainer returns a running container mounting volume and the path it
// is mounted at, or an empty container name when there is none.
func volumeContainer(ctx context.Context, dockerClient *docker.Client, volume string) (string, string, error) {
	containers, err := dockerClient.ContainerList(ctx, types.ContainerListOptions{
		Filters: filters.NewArgs(filters.Arg("volume", volume), filters.Arg("status", "running")),
	})
	if err != nil {
		return "", "", fmt.Errorf("failed to list containers: %w", err)
	}
	for _, c := range containers {
		for _, m := range c.Mounts {
			if m.Name == volume {
				return c.ID, m.Destination, nil
			}
		}
	}
	return "", "", nil
}
