package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

const (
	maxDockerPreviewStacks   = 4
	maxDockerPreviewServices = 8
	maxDockerPreviewBuilds   = 4
	dockerStackMemory        = 4 << 30
	dockerStackNanoCPUs      = 4_000_000_000
	minDockerServiceNanoCPUs = 10_000_000
	dockerServicePids        = 256
	dockerServiceStorage     = "1G"
	maxDockerImageVolumes    = 8
	dockerImageVolumeOptions = "rw,nosuid,nodev,size=256m"
)

func validateDockerPreviewBudget(spec *ComposeSpec) error {
	if len(spec.Services) > maxDockerPreviewServices {
		return fmt.Errorf("Docker previews support at most %d services", maxDockerPreviewServices)
	}
	memoryLeft, cpusLeft := int64(dockerStackMemory), int64(dockerStackNanoCPUs)
	builds := 0
	for _, svc := range spec.Services {
		if svc == nil {
			return errors.New("Docker preview has an empty service")
		}
		if strings.TrimSpace(svc.Build) != "" {
			builds++
		}
		if svc.Limits != nil && math.IsNaN(svc.Limits.CPU) {
			return errors.New("Docker preview CPU limits must be numeric")
		}
		memory, cpu := resolveLimits(svc.Limits)
		if cpu < minDockerServiceNanoCPUs {
			return errors.New("Docker preview services require at least 0.01 CPUs")
		}
		if memory <= 0 || memory > memoryLeft || cpu > cpusLeft {
			return errors.New("Docker previews have a total budget of 4 GiB of memory and 4 CPUs")
		}
		memoryLeft -= memory
		cpusLeft -= cpu
	}
	if builds > maxDockerPreviewBuilds {
		return fmt.Errorf("Docker previews support at most %d build services", maxDockerPreviewBuilds)
	}
	return nil
}

func (d *Deployer) prepareDockerPreviewStorage(ctx context.Context) (paths []string, result error) {
	// Docker applies its current default read-only paths at create time.
	// Read them from an unstarted trusted container before adding the
	// daemon-generated network files, which live outside the layer quota.
	id, err := d.createComposeContainer(ctx, "hatch-docker-preflight-"+strings.ToLower(rand.Text()), composeCreateBody{
		Image: d.relayImage,
		HostConfig: composeHostConfig{
			NetworkMode: "none", ReadonlyRootfs: true,
			StorageOpt: map[string]string{"size": dockerServiceStorage},
			LogConfig:  dockerPreviewLogConfig(),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("Docker writable layer quota check: %w", err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		result = errors.Join(result, d.remove(cleanup, id))
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.dockerURL("/containers/"+url.PathEscape(id)+"/json"), nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Docker read-only path check returned HTTP %d", resp.StatusCode)
	}
	var config struct {
		HostConfig struct {
			ReadonlyPaths []string
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&config); err != nil {
		return nil, err
	}
	if len(config.HostConfig.ReadonlyPaths) == 0 {
		return nil, errors.New("Docker did not report its default read-only paths")
	}
	return append(config.HostConfig.ReadonlyPaths, "/etc/hostname", "/etc/hosts", "/etc/resolv.conf"), nil
}

func dockerPreviewImageVolumes(image *dockerImageInfo) (map[string]string, error) {
	if len(image.Config.Volumes) > maxDockerImageVolumes {
		return nil, fmt.Errorf("Docker preview images may declare at most %d volumes", maxDockerImageVolumes)
	}
	if len(image.Config.Volumes) == 0 {
		return nil, nil
	}
	volumes := make(map[string]string, len(image.Config.Volumes))
	for volume := range image.Config.Volumes {
		if !path.IsAbs(volume) || path.Clean(volume) != volume || volume == "/" {
			return nil, errors.New("Docker preview image declares an invalid volume path")
		}
		for _, reserved := range []string{"/dev", "/proc", "/sys", "/etc/hostname", "/etc/hosts", "/etc/resolv.conf"} {
			if volume == reserved || strings.HasPrefix(volume, reserved+"/") {
				return nil, errors.New("Docker preview image declares a volume under a reserved path")
			}
		}
		volumes[volume] = dockerImageVolumeOptions
	}
	return volumes, nil
}

func (d *Deployer) checkDockerResourceSupport(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.dockerURL("/info"), nil)
	if err != nil {
		return err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Docker resource support check returned HTTP %d", resp.StatusCode)
	}
	var info struct {
		MemoryLimit  bool
		SwapLimit    bool
		CPUCfsQuota  bool
		PidsLimit    bool
		Driver       string
		DriverStatus [][2]string
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return err
	}
	if !info.MemoryLimit || !info.SwapLimit || !info.CPUCfsQuota || !info.PidsLimit {
		return errors.New("Docker previews require working memory, swap, CPU quota and PID controllers")
	}
	switch info.Driver {
	case "btrfs", "zfs":
		return nil
	case "overlay2":
		for _, item := range info.DriverStatus {
			if item[0] == "Backing Filesystem" && strings.EqualFold(item[1], "xfs") {
				return nil
			}
		}
	}
	return errors.New("Docker previews require writable-layer quotas on btrfs, zfs or overlay2 on XFS with project quotas")
}

// The per-preview network reserves capacity before image builds start and is
// counted across coordinator restarts. The Docker runtime runs one coordinator.
func (d *Deployer) reserveDockerPreviewNetwork(ctx context.Context, ref PreviewRef) (bool, error) {
	d.dockerPreviewMu.Lock()
	defer d.dockerPreviewMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	networks, err := d.listDockerPreviewNetworks(ctx)
	if err != nil {
		return false, err
	}
	self := previewLocator{repo: strings.ToLower(ref.Repo), pr: ref.PR}
	name := networkName(dockerRepoSlug(ref.Repo), ref.PR)
	otherSlots := 0
	for _, network := range networks {
		owner, ok := dockerPreviewOwner(network.Labels)
		if !ok || owner != self || network.Name != name {
			otherSlots++
		}
	}
	if otherSlots >= maxDockerPreviewStacks {
		return false, fmt.Errorf("all %d Docker preview slots are occupied", maxDockerPreviewStacks)
	}
	// A redeploy keeps first claim on its slot while the old network is
	// replaced. Declining admission above leaves the old preview intact.
	if err := d.destroyStack(ctx, ref.Repo, ref.PR); err != nil {
		return false, fmt.Errorf("clean previous preview: %w", err)
	}
	// A failed create response can still have allocated the network.
	return true, d.ensureNetwork(ctx, ref.Repo, ref.PR)
}

type dockerPreviewNetwork struct {
	Name   string
	Labels map[string]string
}

func (d *Deployer) listDockerPreviewNetworks(ctx context.Context) ([]dockerPreviewNetwork, error) {
	query := url.Values{"filters": {`{"label":["hatch.managed=true"]}`}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.dockerURL("/networks?"+query.Encode()), nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Docker preview network list returned HTTP %d", resp.StatusCode)
	}
	var networks []dockerPreviewNetwork
	if err := json.NewDecoder(resp.Body).Decode(&networks); err != nil {
		return nil, err
	}
	matching := networks[:0]
	for _, network := range networks {
		if network.Labels["hatch.managed"] == "true" &&
			(strings.HasPrefix(network.Name, "hatch-net-") || strings.HasPrefix(network.Name, "hatch-v2-net-")) {
			matching = append(matching, network)
		}
	}
	return matching, nil
}
