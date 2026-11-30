package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

const maxDockerBuildImage = 1 << 30

var errDockerBuildImageTooLarge = errors.New("Docker preview build image exceeds 1 GiB")

type dockerBuildExport struct {
	tag    string
	writer *boundedDockerImage
}

type boundedDockerImage struct {
	dst       io.Writer
	remaining int64
	cancel    context.CancelFunc
	exceeded  bool
}

func (out *boundedDockerImage) Write(p []byte) (int, error) {
	if int64(len(p)) > out.remaining {
		out.exceeded = true
		out.cancel()
		return 0, errDockerBuildImageTooLarge
	}
	n, err := out.dst.Write(p)
	out.remaining -= int64(n)
	return n, err
}

func (d *Deployer) dockerPreviewNeedsBuild(spec *ComposeSpec) (bool, error) {
	for _, svc := range spec.Services {
		if strings.TrimSpace(svc.Build) != "" {
			if d.kubeBuilder == nil && !d.trustLocalDockerBuilds {
				return false, errors.New("Docker preview builds require an isolated BuildKit configured with HATCH_BUILDKIT_ADDR")
			}
			return true, nil
		}
	}
	return false, nil
}

func (d *Deployer) buildDockerPreviewImages(ctx context.Context, ref PreviewRef, spec *ComposeSpec, order []string, slug string) (map[string]string, error) {
	images := make(map[string]string)
	var source string
	if d.kubeBuilder != nil {
		var err error
		source, err = os.MkdirTemp("", "hatch-docker-build-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(source)
		if err := d.downloadBuildSource(ctx, ref, source); err != nil {
			return nil, err
		}
	}
	for _, name := range order {
		svc := spec.Services[name]
		if strings.TrimSpace(svc.Build) == "" {
			continue
		}
		tag := buildTag(slug, ref.PR, name, ref.SHA)
		if d.kubeBuilder != nil {
			image, err := d.buildDockerImageArchive(ctx, ref, name, svc, source, tag)
			if err != nil {
				return nil, fmt.Errorf("build %s: %w", name, err)
			}
			images[name] = image
			continue
		}
		// The opt-in local builder is for trusted repositories. Pre-pull
		// base images for Docker daemons that need a metadata session.
		if !d.trustLocalDockerBuilds {
			return nil, errors.New("local Docker builds are disabled")
		}
		d.ensureBaseImagesForService(ctx, ref.Repo, ref.SHA, svc.Build, svc.Dockerfile, ref.InstallationID)
		if err := d.build(ctx, ref.Repo, ref.PR, ref.SHA, name, tag, svc.Dockerfile, ref.InstallationID); err != nil {
			return nil, fmt.Errorf("build %s: %w", name, err)
		}
		images[name] = tag
	}
	return images, nil
}

func (d *Deployer) buildDockerImageArchive(ctx context.Context, ref PreviewRef, name string, svc *ComposeService, source, tag string) (string, error) {
	archive, err := os.CreateTemp("", "hatch-docker-image-")
	if err != nil {
		return "", err
	}
	defer archive.Close()
	// The open descriptor remains readable on Linux. A crash cannot
	// leave the archive on disk or expose the image via an output registry.
	if err := os.Remove(archive.Name()); err != nil {
		return "", err
	}
	buildCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	out := &boundedDockerImage{dst: archive, remaining: maxDockerBuildImage, cancel: cancel}
	if _, _, err := d.buildRemoteImage(buildCtx, ref, name, svc, source, &dockerBuildExport{tag: tag, writer: out}); err != nil {
		return "", err
	}
	size := maxDockerBuildImage - out.remaining
	if size == 0 {
		return "", errors.New("BuildKit returned an empty Docker image archive")
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	if err := d.loadDockerPreviewImage(ctx, archive, size); err != nil {
		return "", err
	}
	info, err := d.inspectDockerImage(ctx, tag)
	if err != nil {
		return "", err
	}
	return info.ID, nil
}

func (d *Deployer) loadDockerPreviewImage(ctx context.Context, archive io.Reader, size int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.dockerURL("/images/load?quiet=1"), io.LimitReader(archive, size))
	if err != nil {
		return err
	}
	// The optional Docker body filter buffers Content-Length requests.
	// Stream the bounded tar instead of making the filter copy it all.
	req.ContentLength = -1
	req.Close = true
	req.Header.Set("Content-Type", "application/x-tar")
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	const maxLoadResponse = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLoadResponse+1))
	if err != nil || len(body) > maxLoadResponse {
		return errors.New("could not read bounded Docker image load response")
	}
	if resp.StatusCode >= 400 || bytes.Contains(body, []byte(`"error"`)) {
		return fmt.Errorf("Docker could not load the build archive: %s", truncate(string(body), 200))
	}
	return nil
}
