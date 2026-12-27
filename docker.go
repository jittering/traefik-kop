package traefikkop

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/docker/cli/cli/connhelper"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/go-connections/nat"
	"github.com/pkg/errors"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/traefik/traefik/v3/pkg/provider/docker"
)

// Copied from traefik. See docker provider package for original impl

type dockerCache struct {
	client  client.APIClient
	list    []container.Summary
	details map[string]container.InspectResponse
	expires time.Time
}

// Must be 0 for unix socket?
// Non-zero throws an error
const defaultTimeout = time.Duration(0)

func createDockerClient(endpoint string, opts ...client.Opt) (client.APIClient, error) {
	opts = append([]client.Opt{client.WithHost(endpoint), client.WithUserAgent("traefik-kop " + Version)}, opts...)

	// Use API version negotiation for compatibility with both old and new Docker daemons
	// This fixes the issue with Docker CE 29.0.0 which requires minimum API version 1.44
	opts = append(opts, client.WithAPIVersionNegotiation())

	return client.NewClientWithOpts(opts...)
}

func upstreamDockerClient(cfg docker.ClientConfig) (client.APIClient, error) {
	opts := []client.Opt{client.WithTLSClientConfigFromEnv(), client.WithVersionFromEnv()}
	helper, err := connhelper.GetConnectionHelper(cfg.Endpoint)
	if err != nil {
		return nil, err
	}
	if helper != nil {
		cfg.Endpoint = helper.Host
		opts = append(opts, client.WithDialContext(helper.Dialer))
	} else if cfg.TLS != nil {
		tlsConfig, err := cfg.TLS.CreateTLSConfig(context.Background())
		if err != nil {
			return nil, err
		}
		opts = append(opts, client.WithHTTPClient(&http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig}}))
	}
	if cfg.Username != "" && cfg.Password != "" {
		auth := base64.StdEncoding.EncodeToString([]byte(cfg.Username + ":" + cfg.Password))
		opts = append(opts, client.WithHTTPHeaders(map[string]string{"Authorization": "Basic " + auth}))
	}
	opts = append(opts, client.WithTimeout(time.Duration(cfg.HTTPClientTimeout)))
	return createDockerClient(cfg.Endpoint, opts...)
}

// populate the cache with the current list of running containers and their details.
//
// Cache expires after 30 seconds.
func (dc *dockerCache) populate() error {
	if time.Now().After(dc.expires) {
		dc.list = nil
		dc.details = make(map[string]container.InspectResponse)
	}

	if dc.list == nil {
		var err error
		dc.list, err = dc.client.ContainerList(context.Background(), container.ListOptions{})
		if err != nil {
			return errors.Wrap(err, "failed to list containers")
		}
	}

	for _, c := range dc.list {
		var container container.InspectResponse
		var ok bool
		if container, ok = dc.details[c.ID]; !ok {
			var err error
			container, err = dc.client.ContainerInspect(context.Background(), c.ID)
			if err != nil {
				return errors.Wrapf(err, "failed to inspect container %s", c.ID)
			}
			dc.details[c.ID] = container
		}

		// normalize labels
		labels := make(map[string]string, len(container.Config.Labels))
		for k, v := range container.Config.Labels {
			labels[strings.ToLower(k)] = v
		}
		container.Config.Labels = labels
	}

	dc.expires = time.Now().Add(5 * time.Second) // cache expires in 30 seconds

	return nil
}

// looks up the docker container by finding the matching service or router traefik label
func (dc *dockerCache) findContainerByServiceName(svcType string, svcName string, routerName string) (container.InspectResponse, error) {
	err := dc.populate()
	if err != nil {
		return container.InspectResponse{}, err
	}

	svcName = stripDocker(svcName)
	routerName = stripDocker(routerName)

	for _, container := range dc.details {
		// check labels, whose keys populate() lowercased
		svcNeedle := strings.ToLower(fmt.Sprintf("traefik.%s.services.%s.", svcType, svcName))
		routerNeedle := strings.ToLower(fmt.Sprintf("traefik.%s.routers.%s.", svcType, routerName))
		for k := range container.Config.Labels {
			if strings.HasPrefix(k, svcNeedle) || (routerName != "" && strings.HasPrefix(k, routerNeedle)) {
				log.Debug().Msgf("found container '%s' (%s) for service '%s'", container.Name, container.ID, svcName)
				return container, nil
			}
		}
	}

	return container.InspectResponse{}, errors.Errorf("service label not found for %s/%s", svcType, svcName)
}

// Check if the port is explicitly set via label
func isPortSet(container container.InspectResponse, svcType string, svcName string) string {
	svcName = stripDocker(svcName)
	needle := fmt.Sprintf("traefik.%s.services.%s.loadbalancer.server.port", svcType, svcName)
	return container.Config.Labels[strings.ToLower(needle)]
}

// getServicePortBinding resolves an internal port for the service's transport.
// Runtime bindings contain the actual host port for ephemeral publications.
func getServicePortBinding(container container.InspectResponse, svcType, port string) string {
	protocol := "tcp"
	if svcType == "udp" {
		protocol = "udp"
	}
	key := nat.Port(port + "/" + protocol)
	var maps []nat.PortMap
	if container.NetworkSettings != nil {
		maps = append(maps, container.NetworkSettings.Ports)
	}
	if container.HostConfig != nil {
		maps = append(maps, container.HostConfig.PortBindings)
	}
	for _, bindings := range maps {
		for _, binding := range bindings[key] {
			if binding.HostPort != "" && binding.HostPort != "0" {
				return binding.HostPort
			}
		}
	}
	return ""
}

// getPortBinding checks the docker container config for a port binding for the
// service. Currently this will only work if a single port is mapped/exposed.
//
// i.e., it looks for the following from a docker-compose service:
//
// ports:
//   - 5555:5555
//
// If more than one port is bound (e.g., for a service like minio), then this
// detection will fail. Instead, the user should explicitly set the port in the
// label.
func getPortBinding(container container.InspectResponse) (string, error) {
	log.Debug().Msg("looking for port in host config bindings")
	numBindings := len(container.HostConfig.PortBindings)
	log.Debug().Msgf("found %d host-port bindings", numBindings)
	if numBindings > 1 {
		return "", errors.Errorf("found more than one host-port binding for container '%s' (%s)", container.Name, portBindingString(container.HostConfig.PortBindings))
	}
	for _, v := range container.HostConfig.PortBindings {
		if len(v) > 1 {
			return "", errors.Errorf("found more than one host-port binding for container '%s' (%s)", container.Name, portBindingString(container.HostConfig.PortBindings))
		}
		if len(v) > 0 && v[0].HostPort != "" && v[0].HostPort != "0" {
			log.Debug().Msgf("found host-port binding %s", v[0].HostPort)
			return v[0].HostPort, nil
		}
	}

	// check for a randomly set port via --publish-all
	if container.NetworkSettings != nil && len(container.NetworkSettings.Ports) == 1 {
		log.Debug().Msg("looking for [randomly set] port in network settings")
		for _, v := range container.NetworkSettings.Ports {
			if len(v) > 0 {
				port := v[0].HostPort
				if port != "" {
					if len(v) > 1 {
						log.Warn().Msgf("found %d port(s); trying the first one", len(v))
					}
					return port, nil
				}
			}
		}
	} else {
		log.Debug().Msg("skipping network settings check, no ports found")
	}

	return "", errors.Errorf("no host-port binding found for container '%s'", container.Name)
}

func logJSON(name string, v interface{}) {
	log.Debug().Func(func(e *zerolog.Event) {
		data, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			e.Msgf("failed to marshal: %s", err)
		} else {
			e.Msgf("json dump of %s", name)
			fmt.Println(string(data))
		}
	})
}

// Convert host:container port binding map to a compact printable string
func portBindingString(bindings nat.PortMap) string {
	s := []string{}
	for k, v := range bindings {
		if len(v) > 0 {
			containerPort := strings.TrimSuffix(string(k), "/tcp")
			containerPort = strings.TrimSuffix(string(containerPort), "/udp")
			s = append(s, fmt.Sprintf("%s:%s", v[0].HostPort, containerPort))
		}
	}
	return strings.Join(s, ", ")
}

// stripDocker removes the @docker suffix from a service name.
// This is used to normalize service names when storing or retrieving them from the store.
func stripDocker(svcName string) string {
	return strings.TrimSuffix(svcName, "@docker")
}
