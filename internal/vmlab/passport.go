package vmlab

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

const ns3Root = "/home/vmlab/vmlab-stage1/ns-allinone-3.44/ns-3.44"
const ns3Binary = ns3Root + "/build/scratch/ns3.44-vmlab-gateway"

type ns3Build struct {
	Version          string `json:"version"`
	Compiler         string `json:"compiler"`
	BuildType        string `json:"cmake_build_type"`
	ScenarioSHA256   string `json:"scenario_sha256"`
	ExecutableSHA256 string `json:"executable_sha256"`
}

func parseNS3Build(info string) (ns3Build, error) {
	values := make(map[string]string)
	for _, line := range strings.Split(info, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok {
			values[key] = value
		}
	}
	b := ns3Build{values["version"], values["compiler"], values["cmake_build_type"], values["source_sha256"], values["executable_sha256"]}
	if b.Version == "" || b.Compiler == "" || b.BuildType == "" || !shaRE.MatchString(b.ScenarioSHA256) || !shaRE.MatchString(b.ExecutableSHA256) {
		return b, fmt.Errorf("incomplete ns-3 build information; rebuild with stand/build-model.sh")
	}
	if b.ScenarioSHA256 != values["source_on_disk_sha256"] {
		return b, fmt.Errorf("ns-3 executable source fingerprint differs from the deployed scenario; rebuild with stand/build-model.sh")
	}
	return b, nil
}

func captureCommand(point, nic string) string {
	return "setpriv --reuid=vmlab --regid=vmlab --init-groups /usr/local/libexec/vmlab-control/tcpdump -p -i " + nic + " -s 0 -w " + point + ".pcap 'tcp port 443'"
}

func recordPassport(ctx context.Context, v virtualBox, s *projectStore, guests map[string]*ssh.Client, local string) (map[string]string, ns3Build, []Artifact, error) {
	var build ns3Build
	var entries []Artifact
	if err := os.Mkdir(filepath.Join(local, "passport"), 0700); err != nil {
		return nil, build, nil, err
	}
	save := func(name, contents string) error {
		rel := "passport/" + name
		if err := os.WriteFile(localPath(local, rel), []byte(contents), 0600); err != nil {
			return err
		}
		item, err := localArtifact(local, rel)
		if err == nil {
			entries = append(entries, item)
		}
		return err
	}
	box, err := v.command(ctx, "--version")
	if err != nil {
		return nil, build, nil, err
	}
	if err = save("virtualbox.txt", box); err != nil {
		return nil, build, nil, err
	}
	versionCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	shark, err := exec.CommandContext(versionCtx, tsharkPath(), "--version").Output()
	cancel()
	if err != nil {
		return nil, build, nil, err
	}
	if err = save("tshark.txt", string(shark)); err != nil {
		return nil, build, nil, err
	}
	hostCtx, cancelHost := context.WithTimeout(ctx, 30*time.Second)
	host, err := exec.CommandContext(hostCtx, "cmd.exe", "/d", "/c", "ver").Output()
	cancelHost()
	if err != nil {
		return nil, build, nil, err
	}
	if err = save("windows.txt", string(host)); err != nil {
		return nil, build, nil, err
	}
	first, _, _ := strings.Cut(string(shark), "\n")
	versions := map[string]string{"go": runtime.Version(), "virtualbox": strings.TrimSpace(box), "tshark": strings.TrimSpace(first)}
	machines, err := s.machines(ctx)
	if err != nil {
		return nil, build, nil, err
	}
	for _, m := range machines {
		raw, err := v.command(ctx, "showvminfo", m.UUID, "--machinereadable")
		if err != nil {
			return nil, build, nil, err
		}
		if err = save(m.Role+"-virtualbox.txt", raw); err != nil {
			return nil, build, nil, err
		}
		var guest strings.Builder
		script := `show() { printf '\n$ %s\n' "$*"; "$@"; }
show cat /etc/os-release
show uname -r
show ip -br link
show ip -d link show
show ip -br addr
show ip route
`
		var tool string
		switch m.Role {
		case "client":
			tool = "curl --version"
			script += "show rpm -qf \"$(command -v curl)\"\n"
		case "network":
			tool = "/bin/tcpdump --version"
			script += `show rpm -qf /bin/tcpdump /sbin/ethtool
show /sbin/ethtool -k enp0s8
show /sbin/ethtool -k enp0s9
show cat /proc/sys/net/ipv4/ip_forward
show ip -br link show type bridge
show /sbin/getcap /usr/local/libexec/vmlab-control/tcpdump
show sysctl net.core.rmem_default net.core.rmem_max
`
		case "server":
			tool = "/usr/sbin/nginx -v 2>&1"
			script += "show rpm -qf /usr/sbin/nginx\n"
		}
		if err = rootCommand(ctx, guests[m.Role], script+"show "+tool, &guest); err != nil {
			return nil, build, nil, fmt.Errorf("%s passport: %w", m.Role, err)
		}
		if err = save(m.Role+"-guest.txt", guest.String()); err != nil {
			return nil, build, nil, err
		}
		var version strings.Builder
		if err = rootCommand(ctx, guests[m.Role], "grep -E '^(PRETTY_NAME|VERSION_ID)=' /etc/os-release\nuname -r\n"+tool, &version); err != nil {
			return nil, build, nil, err
		}
		versions[m.Role] = strings.TrimSpace(version.String())
	}
	var rawBuild strings.Builder
	script := "cd " + shellQuote(ns3Root) + "\n" + ns3EvidenceScript()
	if err = rootCommand(ctx, guests["network"], script, &rawBuild); err != nil {
		return nil, build, nil, err
	}
	if err = save("ns3-build.txt", rawBuild.String()); err != nil {
		return nil, build, nil, err
	}
	build, err = parseNS3Build(rawBuild.String())
	if err != nil {
		return nil, build, nil, err
	}
	if err = save("capture.txt", captureCommand("left", "enp0s8")+"\n"+captureCommand("right", "enp0s9")+"\nBuffer: libpcap default (no -B argument).\n"); err != nil {
		return nil, build, nil, err
	}
	return versions, build, entries, nil
}

// ns3EvidenceScript prints the build facts that the binary's --build-info does
// not report itself. It runs inside the ns-3 directory and is shared by the
// acceptance passport and the automated model check.
func ns3EvidenceScript() string {
	return `printf 'version='; cat VERSION
` + shellQuote(ns3Binary) + ` --build-info
printf 'executable_sha256='; sha256sum ` + shellQuote(ns3Binary) + ` | cut -d ' ' -f 1
printf 'source_on_disk_sha256='; sha256sum scratch/vmlab-gateway.cc | cut -d ' ' -f 1
sed -n 's/^CMAKE_BUILD_TYPE:[^=]*=/cmake_build_type=/p' cmake-cache/CMakeCache.txt
grep -E '^(CMAKE_CXX_COMPILER|NS3_ENABLED_MODULES):' cmake-cache/CMakeCache.txt || :
`
}
