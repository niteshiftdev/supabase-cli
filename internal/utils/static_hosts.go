package utils

import (
	"context"
	"encoding/binary"
	"net"
	"os"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/go-errors/errors"
)

const (
	staticIPOffset = 10
	staticSubnet   = "172.30.0.0/16"
	staticGateway  = "172.30.0.1"
)

var (
	useStaticHosts    bool
	staticHostEntries []string
	staticIPs         map[string]string
	staticNetName     string
)

func ShouldUseStaticHosts() bool {
	return useStaticHosts
}

func StaticHostEntries() []string {
	return staticHostEntries
}

func StaticIPFor(containerName string) (string, bool) {
	ip, ok := staticIPs[containerName]
	return ip, ok
}

// Enable static /etc/hosts mapping when dockerd runs without iptables.
func shouldEnableStaticHosts() bool {
	if os.Getenv("SUPABASE_STATIC_HOSTS") == "1" || os.Getenv("SUPABASE_NO_DOCKER_DNS") == "1" {
		return true
	}
	// Detect common DinD bootstrap scripts that disable iptables.
	if data, err := os.ReadFile("/start-dockerd.sh"); err == nil {
		if strings.Contains(string(data), "--iptables=false") {
			return true
		}
	}
	// Best-effort auto-detect dockerd --iptables=false on Linux.
	if cmdline, err := os.ReadFile("/proc/1/cmdline"); err == nil && strings.Contains(string(cmdline), "dockerd") {
		if strings.Contains(string(cmdline), "--iptables=false") {
			return true
		}
	}
	if pid, err := os.ReadFile("/var/run/docker.pid"); err == nil {
		if data, err := os.ReadFile("/proc/" + strings.TrimSpace(string(pid)) + "/cmdline"); err == nil {
			if strings.Contains(string(data), "--iptables=false") {
				return true
			}
		}
	}
	return false
}

type serviceHost struct {
	ID      string
	Aliases []string
}

func getServiceHosts() []serviceHost {
	return []serviceHost{
		{ID: DbId, Aliases: DbAliases},
		{ID: KongId, Aliases: KongAliases},
		{ID: GotrueId, Aliases: GotrueAliases},
		{ID: InbucketId, Aliases: InbucketAliases},
		{ID: RealtimeId, Aliases: RealtimeAliases},
		{ID: RestId, Aliases: RestAliases},
		{ID: StorageId, Aliases: StorageAliases},
		{ID: ImgProxyId, Aliases: ImgProxyAliases},
		{ID: PgmetaId, Aliases: PgmetaAliases},
		{ID: StudioId, Aliases: StudioAliases},
		{ID: EdgeRuntimeId, Aliases: EdgeRuntimeAliases},
		{ID: LogflareId, Aliases: LogflareAliases},
		{ID: VectorId, Aliases: VectorAliases},
		{ID: PoolerId, Aliases: PoolerAliases},
	}
}

func InitStaticHosts(ctx context.Context) error {
	if useStaticHosts || !shouldEnableStaticHosts() {
		return nil
	}
	useStaticHosts = true
	staticNetName = NetId

	// Ensure network exists, then inspect subnet.
	if err := DockerNetworkCreateIfNotExists(ctx, container.NetworkMode(staticNetName), map[string]string{CliProjectLabel: Config.ProjectId, composeProjectLabel: Config.ProjectId}); err != nil {
		return err
	}
	subnet, err := getNetworkSubnet(ctx, staticNetName)
	if err != nil {
		return err
	}
	if subnet == "" {
		// Recreate network with user-configured subnet so static IPs are allowed.
		_ = Docker.NetworkRemove(ctx, staticNetName)
		if err := DockerNetworkCreateIfNotExists(ctx, container.NetworkMode(staticNetName), map[string]string{CliProjectLabel: Config.ProjectId, composeProjectLabel: Config.ProjectId}); err != nil {
			return err
		}
		subnet, err = getNetworkSubnet(ctx, staticNetName)
		if err != nil {
			return err
		}
	}
	if subnet == "" {
		return errors.Errorf("failed to find IPv4 subnet for network: %s", staticNetName)
	}

	services := getServiceHosts()
	ips, err := assignStaticIPs(subnet, len(services))
	if err != nil {
		return err
	}

	staticIPs = make(map[string]string, len(services))
	hostMap := make(map[string]string, len(services)*3)
	for i, svc := range services {
		ip := ips[i]
		staticIPs[svc.ID] = ip
		hostMap[svc.ID] = ip
		for _, alias := range svc.Aliases {
			if alias != "" {
				hostMap[alias] = ip
			}
		}
	}
	staticHostEntries = make([]string, 0, len(hostMap))
	for host, ip := range hostMap {
		staticHostEntries = append(staticHostEntries, host+":"+ip)
	}
	return nil
}

func assignStaticIPs(subnet string, count int) ([]string, error) {
	_, ipnet, err := net.ParseCIDR(subnet)
	if err != nil {
		return nil, errors.Errorf("invalid subnet %s: %w", subnet, err)
	}
	ip := ipnet.IP.To4()
	if ip == nil {
		return nil, errors.Errorf("subnet is not IPv4: %s", subnet)
	}
	ones, bits := ipnet.Mask.Size()
	hostBits := bits - ones
	if hostBits <= 0 {
		return nil, errors.Errorf("invalid subnet size: %s", subnet)
	}
	maxHosts := (1 << hostBits) - 2 // skip network and broadcast
	if staticIPOffset+count > maxHosts {
		return nil, errors.Errorf("subnet %s too small for static IPs", subnet)
	}

	base := binary.BigEndian.Uint32(ip)
	out := make([]string, 0, count)
	for i := 0; i < count; i++ {
		next := base + uint32(staticIPOffset+i)
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], next)
		if !ipnet.Contains(net.IP(b[:])) {
			return nil, errors.Errorf("static ip out of subnet: %s", net.IP(b[:]).String())
		}
		out = append(out, net.IP(b[:]).String())
	}
	return out, nil
}

func getNetworkSubnet(ctx context.Context, name string) (string, error) {
	netInfo, err := Docker.NetworkInspect(ctx, name, network.InspectOptions{})
	if err != nil {
		return "", errors.Errorf("failed to inspect docker network: %w", err)
	}
	for _, cfg := range netInfo.IPAM.Config {
		if cfg.Subnet != "" && strings.Contains(cfg.Subnet, ".") {
			return cfg.Subnet, nil
		}
	}
	return "", nil
}
