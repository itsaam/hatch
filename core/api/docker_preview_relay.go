package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const dockerRelayPort = "8080"

func validatePreviewImageLabels(image *dockerImageInfo) error {
	// Docker inherits labels from the image. Preview authors cannot set
	// Traefik configuration on their containers through that channel.
	for key := range image.Config.Labels {
		if strings.HasPrefix(strings.ToLower(key), "traefik.") {
			return errors.New("preview images must not carry Traefik labels")
		}
	}
	return nil
}

func dockerPreviewPort(svc *ComposeService, image *dockerImageInfo) string {
	if svc.Port > 0 {
		return strconv.Itoa(svc.Port)
	}
	firstTCPPort := 0
	if strings.TrimSpace(svc.Build) != "" {
		for entry := range image.Config.ExposedPorts {
			portText, protocol, _ := strings.Cut(entry, "/")
			if protocol != "" && protocol != "tcp" {
				continue
			}
			port, err := strconv.Atoi(portText)
			if err == nil && port > 0 && port <= 65535 && (firstTCPPort == 0 || port < firstTCPPort) {
				firstTCPPort = port
			}
		}
	}
	if firstTCPPort != 0 {
		return strconv.Itoa(firstTCPPort)
	}
	return "80"
}

func dockerRelayUpstream(alias, port string) (*url.URL, error) {
	n, err := strconv.Atoi(port)
	if !strings.HasPrefix(alias, "hatch-upstream-") || !kubeDNSLabel.MatchString(alias) ||
		err != nil || n < 1 || n > 65535 {
		return nil, errors.New("invalid Docker preview relay target")
	}
	return &url.URL{Scheme: "http", Host: net.JoinHostPort(alias, strconv.Itoa(n))}, nil
}

func (d *Deployer) runComposeRelay(ctx context.Context, ref PreviewRef, slug, host, alias, port string) error {
	if _, err := dockerRelayUpstream(alias, port); err != nil {
		return err
	}
	if d.relayImage == "" {
		return errors.New("Docker preview relay image is not configured")
	}
	name := fmt.Sprintf("hatch-v2-relay-%s-%d", slug, ref.PR)
	router := fmt.Sprintf("hatch-v2-pr-%s-%d", slug, ref.PR)
	routerPrefix := "traefik.http.routers." + router
	labels := dockerStackLabels(ref, slug)
	labels["hatch.relay"] = "true"
	labels["traefik.enable"] = "true"
	labels["traefik.docker.network"] = d.network
	labels[routerPrefix+".rule"] = fmt.Sprintf("Host(`%s`)", host)
	labels[routerPrefix+".entrypoints"] = "websecure"
	labels[routerPrefix+".tls"] = "true"
	labels[routerPrefix+".tls.certresolver"] = "letsencrypt"
	labels["traefik.http.services."+router+".loadbalancer.server.port"] = dockerRelayPort

	privateNetwork := networkName(slug, ref.PR)
	id, err := d.createComposeContainer(ctx, name, composeCreateBody{
		Image: d.relayImage, Entrypoint: []string{"/app/api"},
		Cmd: []string{"preview-relay", alias, port}, User: "65534:65534", Labels: labels,
		HostConfig: composeHostConfig{
			RestartPolicy: restartPolicy{Name: "unless-stopped"},
			NetworkMode:   privateNetwork, Memory: 64 << 20, NanoCPUs: 250_000_000, PidsLimit: 64,
			MemorySwap: 64 << 20, LogConfig: dockerPreviewLogConfig(),
			ReadonlyRootfs: true, CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges=true"},
			Sysctls: map[string]string{"net.ipv4.ip_forward": "0", "net.ipv6.conf.all.forwarding": "0"},
		},
		Networking: composeNetworking{EndpointsConfig: map[string]composeEndpoint{privateNetwork: {}}},
		Healthcheck: &dockerHealthcheck{
			Test:     []string{"CMD", "/app/api", "preview-relay-health", alias, port},
			Interval: int64(2 * time.Second), Timeout: int64(4 * time.Second), Retries: 20,
		},
	})
	if err != nil {
		return err
	}
	if err := d.connectNetwork(ctx, d.network, id); err != nil {
		return fmt.Errorf("connect preview relay: %w", err)
	}
	if err := d.startComposeContainer(ctx, name, id); err != nil {
		return err
	}
	return d.waitHealthy(ctx, id, true)
}

func dockerPreviewRelay(target *url.URL) http.Handler {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(target)
			req.Out.Host = req.In.Host
			req.Out.Header["X-Forwarded-For"] = req.In.Header.Values("X-Forwarded-For")
			req.SetXForwarded()
			req.Out.Header.Set("X-Forwarded-Proto", "https")
		},
	}
}

func relayTargetFromArgs(args []string) (*url.URL, error) {
	if len(args) != 2 {
		return nil, errors.New("preview relay requires an alias and port")
	}
	return dockerRelayUpstream(args[0], args[1])
}

func checkDockerPreviewRelay(args []string) error {
	target, err := relayTargetFromArgs(args)
	if err != nil {
		return err
	}
	for _, address := range []string{"127.0.0.1:" + dockerRelayPort, target.Host} {
		conn, err := net.DialTimeout("tcp", address, time.Second)
		if err != nil {
			return fmt.Errorf("preview relay readiness: %w", err)
		}
		_ = conn.Close()
	}
	return nil
}

func serveDockerPreviewRelay(args []string) error {
	target, err := relayTargetFromArgs(args)
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr: ":" + dockerRelayPort, Handler: dockerPreviewRelay(target),
		ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute,
	}
	return server.ListenAndServe()
}
