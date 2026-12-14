package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// kitBoundContainerInspectLimit bounds the one read-only container inspect
// per bound container (component-verification-runner invariant 41). Tests
// shorten it.
var kitBoundContainerInspectLimit = 10 * time.Second

// kitBoundContainerRecord is the only part of a container record the check
// reads. No other field is used or echoed.
type kitBoundContainerRecord struct {
	ID    string `json:"Id"`
	State struct {
		Running bool `json:"Running"`
	} `json:"State"`
	NetworkSettings struct {
		Ports map[string][]struct {
			HostIP   string `json:"HostIp"`
			HostPort string `json:"HostPort"`
		} `json:"Ports"`
	} `json:"NetworkSettings"`
}

// kitDockerEndpointCheck refuses before start when the Docker endpoint is not
// a local unix socket (component-verification-runner invariant 42). The
// toolchain loader admits only unix:// endpoints, so the default endpoint is
// the only other value.
func kitDockerEndpointCheck(subject, endpoint string) error {
	path, ok := strings.CutPrefix(endpoint, "unix://")
	if ok {
		if info, err := os.Stat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
			return nil
		}
	}
	return &kitPreflightError{message: fmt.Sprintf("bound container check refused %s: Docker endpoint %s is not a unix socket; no attempt was started; remedy: start Docker on this host, or set the verification_toolchains DOCKER_HOST setting to its unix:// socket", subject, endpoint)}
}

// kitInspectBoundContainers runs one read-only `docker container inspect
// <full id>` per bound container before any attempt starts. It is a check
// against an accidental wrong target: a container that is gone, replaced,
// stopped, or that does not publish the granted database port. It is not a
// sandbox and does not limit what the admitted kit may do in the container.
// It changes nothing in Docker and is never called during reconciliation.
func kitInspectBoundContainers(ctx context.Context, subject string, toolchain kitToolchain, docker *kitResolvedTool, endpoint, attemptRoot string, bound []kitBoundContainer) error {
	for _, c := range bound {
		if failed, remedy := kitInspectBoundContainer(ctx, toolchain, docker, endpoint, attemptRoot, c); failed != "" {
			return &kitPreflightError{message: fmt.Sprintf("bound container check refused %s: binding %s container %s: %s; no attempt was started; remedy: %s", subject, c.binding, c.id, failed, remedy)}
		}
	}
	return nil
}

// kitInspectBoundContainer returns the failed check and its remedy, or "".
func kitInspectBoundContainer(ctx context.Context, toolchain kitToolchain, docker *kitResolvedTool, endpoint, attemptRoot string, c kitBoundContainer) (string, string) {
	const replaced = "start the container, or set the container_use target in the operator-selected local kit_permissions outside the checkout to the full ID of the container that replaced it"
	if docker == nil {
		return "docker is missing", "add docker to the subject's toolchain search path"
	}
	endpointRemedy := fmt.Sprintf("check that the Docker endpoint %s answers", endpoint)
	readCtx, cancel := context.WithTimeout(ctx, kitBoundContainerInspectLimit)
	defer cancel()
	command := exec.CommandContext(readCtx, docker.path, "container", "inspect", c.id)
	command.Args[0] = "docker"
	command.Env = append(toolchain.environment(attemptRoot), "DOCKER_HOST="+endpoint)
	stdout, stderr := &kitBoundedOutput{limit: 1 << 20}, &kitBoundedOutput{limit: 64 << 10}
	command.Stdout, command.Stderr = stdout, stderr
	// Its own process group, so a timeout kills every descendant.
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		if command.Process == nil {
			return nil
		}
		return syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
	}
	command.WaitDelay = time.Second
	err := command.Run()
	if readCtx.Err() != nil && errors.Is(readCtx.Err(), context.DeadlineExceeded) {
		return "the command passed its 10 second limit", endpointRemedy
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && strings.Contains(strings.ToLower(stderr.String()), "no such container") {
			return "no container has that ID", replaced
		}
		return "the command failed", endpointRemedy
	}
	if stdout.truncated {
		return "the command failed", endpointRemedy
	}
	var records []kitBoundContainerRecord
	if json.NewDecoder(bytes.NewReader(stdout.Bytes())).Decode(&records) != nil {
		return "the command failed", endpointRemedy
	}
	if len(records) == 0 {
		return "no container has that ID", replaced
	}
	record := records[0]
	if len(records) != 1 || record.ID != c.id {
		return "the record carries another ID", replaced
	}
	if !record.State.Running {
		return "the container is not running", replaced
	}
	if c.database != "" && !kitPublishesGrantedPort(record, c.database) {
		return "the port map does not publish the granted port", replaced
	}
	return "", ""
}

// kitPublishesGrantedPort reports whether some container TCP port is bound
// to the granted host port on the granted loopback IP, or on the unspecified
// address of the same family (component-verification-runner invariant 40).
// Both database wire protocols run over TCP, so a UDP publication of the
// same host port does not count.
func kitPublishesGrantedPort(record kitBoundContainerRecord, target string) bool {
	u, err := url.Parse(target)
	if err != nil {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil {
		return false
	}
	unspecified := net.IPv6unspecified
	if ip.To4() != nil {
		unspecified = net.IPv4zero
	}
	for port, bindings := range record.NetworkSettings.Ports {
		if !strings.HasSuffix(port, "/tcp") {
			continue
		}
		for _, b := range bindings {
			host := net.ParseIP(b.HostIP)
			if b.HostPort == u.Port() && host != nil && (host.Equal(ip) || (host.Equal(unspecified) && (host.To4() != nil) == (ip.To4() != nil))) {
				return true
			}
		}
	}
	return false
}
