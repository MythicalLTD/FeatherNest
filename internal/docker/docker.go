// Package docker wraps the parts of the Docker API FeatherNest uses.
package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

// Labels set on every container FeatherNest manages.
const (
	LabelManaged  = "feathernest.managed"
	LabelInstance = "feathernest.instance"
	LabelServer   = "feathernest.server"
	LabelEngine   = "feathernest.engine"
)

// Client is a thin wrapper around the Docker SDK client.
type Client struct {
	*client.Client
	pullMu sync.Mutex
}

// New connects to the Docker daemon at host.
func New(host string) (*Client, error) {
	c, err := client.NewClientWithOpts(client.WithHost(host), client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, err
	}
	return &Client{Client: c}, nil
}

// EnsureNetwork creates a bridge network when it does not exist yet.
func (c *Client) EnsureNetwork(ctx context.Context, name string, internal bool) error {
	if name == "" {
		return nil
	}
	if _, err := c.NetworkInspect(ctx, name, network.InspectOptions{}); err == nil {
		return nil
	} else if !client.IsErrNotFound(err) {
		return err
	}
	_, err := c.NetworkCreate(ctx, name, network.CreateOptions{
		Driver:   "bridge",
		Internal: internal,
		Labels:   map[string]string{LabelManaged: "true"},
	})
	if err != nil && strings.Contains(err.Error(), "already exists") {
		return nil
	}
	return err
}

// EnsureImage pulls ref when it is missing locally, or always when force is set.
func (c *Client) EnsureImage(ctx context.Context, ref string, force bool) error {
	c.pullMu.Lock()
	defer c.pullMu.Unlock()
	if !force {
		if _, err := c.ImageInspect(ctx, ref); err == nil {
			return nil
		}
	}
	rc, err := c.ImagePull(ctx, ref, image.PullOptions{})
	if err != nil {
		// Fall back to a local copy when the registry is unreachable.
		if _, ierr := c.ImageInspect(ctx, ref); ierr == nil {
			return nil
		}
		return fmt.Errorf("pull %s: %w", ref, err)
	}
	defer rc.Close()
	_, err = io.Copy(io.Discard, rc)
	return err
}

// ExecResult is the outcome of a command run inside a container.
type ExecResult struct {
	ExitCode int
	Stderr   string
}

// ExecOptions configures Exec.
type ExecOptions struct {
	Cmd    []string
	Env    []string
	User   string
	Stdin  io.Reader
	Stdout io.Writer
}

// Exec runs a command in a running container, streaming stdin and stdout.
// Stderr is collected (up to 64 KiB) for error messages.
func (c *Client) Exec(ctx context.Context, containerID string, opts ExecOptions) (*ExecResult, error) {
	created, err := c.ContainerExecCreate(ctx, containerID, container.ExecOptions{
		Cmd:          opts.Cmd,
		Env:          opts.Env,
		User:         opts.User,
		AttachStdin:  opts.Stdin != nil,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return nil, fmt.Errorf("exec create: %w", err)
	}
	attach, err := c.ContainerExecAttach(ctx, created.ID, container.ExecAttachOptions{})
	if err != nil {
		return nil, fmt.Errorf("exec attach: %w", err)
	}
	defer attach.Close()

	stdinErr := make(chan error, 1)
	if opts.Stdin != nil {
		go func() {
			_, err := io.Copy(attach.Conn, opts.Stdin)
			if cw, ok := attach.Conn.(interface{ CloseWrite() error }); ok {
				_ = cw.CloseWrite()
			} else {
				_ = attach.CloseWrite()
			}
			stdinErr <- err
		}()
	} else {
		stdinErr <- nil
	}

	stdout := opts.Stdout
	if stdout == nil {
		stdout = io.Discard
	}
	stderr := &limitedBuffer{max: 64 * 1024}
	outDone := make(chan error, 1)
	go func() {
		_, err := stdcopy.StdCopy(stdout, stderr, attach.Reader)
		outDone <- err
	}()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case err := <-outDone:
		if err != nil {
			return nil, fmt.Errorf("exec stream: %w", err)
		}
	}
	if err := <-stdinErr; err != nil && !errors.Is(err, io.ErrClosedPipe) {
		return nil, fmt.Errorf("exec stdin: %w", err)
	}
	insp, err := c.ContainerExecInspect(ctx, created.ID)
	if err != nil {
		return nil, fmt.Errorf("exec inspect: %w", err)
	}
	return &ExecResult{ExitCode: insp.ExitCode, Stderr: strings.TrimSpace(stderr.String())}, nil
}

// Run is Exec that fails on a non-zero exit code.
func (c *Client) Run(ctx context.Context, containerID string, opts ExecOptions) error {
	res, err := c.Exec(ctx, containerID, opts)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		msg := res.Stderr
		if msg == "" {
			msg = "no error output"
		}
		return fmt.Errorf("%s exited with code %d: %s", opts.Cmd[0], res.ExitCode, msg)
	}
	return nil
}

// Output runs a command and returns its stdout.
func (c *Client) Output(ctx context.Context, containerID string, opts ExecOptions) (string, error) {
	var buf bytes.Buffer
	opts.Stdout = &buf
	if err := c.Run(ctx, containerID, opts); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// ManagedContainers lists every container labelled as FeatherNest's.
func (c *Client) ManagedContainers(ctx context.Context) ([]container.Summary, error) {
	return c.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters.NewArgs(filters.Arg("label", LabelManaged+"=true")),
	})
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		if len(p) > room {
			l.buf.Write(p[:room])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string { return l.buf.String() }
