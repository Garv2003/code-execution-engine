package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/strslice"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/docker/go-units"
	"github.com/garv2003/code-execution-engine/internal/config"
	"github.com/garv2003/code-execution-engine/internal/models"
)

type LanguageSpec struct {
	Image          string `json:"image"`
	Filename       string `json:"filename"`
	CompileCommand string `json:"compile_command"`
	RunCommand     string `json:"run_command"`
	TimeoutMS      int    `json:"timeout_ms"`
	MemoryMB       int64  `json:"memory_mb"`
	HealthCheck    string `json:"health_check_command"`
	// PrepareCommand runs once per image, and its result is saved as a local
	// image that jobs use instead. It is for slow work every job would repeat.
	PrepareCommand string `json:"prepare_command"`
}

type LanguageConfig map[string]LanguageSpec

type DockerSandbox struct {
	cli       *client.Client
	cfg       *config.Config
	languages LanguageConfig

	prepareMu  sync.Mutex
	verifiedMu sync.Mutex
	verified   map[string]struct{}

	// pool is non-nil only when WARM_POOL_ENABLED is set. When nil (the
	// default), Run uses the pristine create-per-run path unchanged.
	pool *warmPool
}

func LoadLanguageConfig(configPath string) (LanguageConfig, error) {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, err
	}

	var langConfig LanguageConfig
	if err := json.Unmarshal(data, &langConfig); err != nil {
		return nil, err
	}

	return langConfig, nil
}

func NewDockerSandbox(cfg *config.Config, langs LanguageConfig) (*DockerSandbox, error) {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, err
	}

	s := &DockerSandbox{
		cli:       cli,
		cfg:       cfg,
		languages: langs,
		verified:  make(map[string]struct{}),
	}

	// OPT-IN: the warm container pool is a latency optimization that is only
	// wired up when WARM_POOL_ENABLED is true. When disabled (the default),
	// s.pool stays nil and Run behaves exactly as before (create-per-run).
	if cfg.WarmPoolEnabled && cfg.WarmPoolSize > 0 {
		s.pool = newWarmPool(s, cfg.WarmPoolSize)
	}

	return s, nil
}

// WarmUp pre-fills the warm container pool for the given languages. It is a
// no-op unless the warm pool is enabled (WARM_POOL_ENABLED). Safe to call in a
// goroutine.
func (s *DockerSandbox) WarmUp(ctx context.Context, languages []string) {
	if s.pool == nil {
		return
	}
	s.pool.Warm(ctx, languages)
}

// Close tears down any warm-pool containers. Safe to call when the pool is
// disabled (no-op) and safe to call more than once.
func (s *DockerSandbox) Close() {
	if s.pool != nil {
		s.pool.Close()
	}
}

func (s *DockerSandbox) isVerified(imageName string) bool {
	s.verifiedMu.Lock()
	defer s.verifiedMu.Unlock()
	_, ok := s.verified[imageName]
	return ok
}

func (s *DockerSandbox) markVerified(imageName string) {
	s.verifiedMu.Lock()
	defer s.verifiedMu.Unlock()
	s.verified[imageName] = struct{}{}
}

func (s *DockerSandbox) PrePullImages(ctx context.Context, languages []string) error {
	var pullErrors []string
	for _, lang := range languages {
		spec, exists := s.languages[lang]
		if !exists {
			slog.Warn("Skipping pre-pull for unsupported language", "language", lang)
			continue
		}

		slog.Info("Pre-pulling Docker image", "language", lang, "image", spec.Image)
		reader, err := s.cli.ImagePull(ctx, spec.Image, image.PullOptions{})
		if err != nil {
			slog.Error("Failed to pull image", "image", spec.Image, "error", err)
			pullErrors = append(pullErrors, spec.Image+": "+err.Error())
			continue
		}
		_, _ = io.Copy(io.Discard, reader)
		reader.Close()
		s.markVerified(spec.Image)
		if _, err := s.ensureImage(ctx, lang, spec); err != nil {
			slog.Error("Failed to prepare image", "language", lang, "error", err)
			pullErrors = append(pullErrors, lang+": "+err.Error())
		}
	}
	if len(pullErrors) > 0 {
		return errors.New("failed to pull images: " + strings.Join(pullErrors, "; "))
	}
	return nil
}

func (s *DockerSandbox) VerifyRuntimes(ctx context.Context) error {
	var verifyErrors []string
	for lang, spec := range s.languages {
		slog.Info("Verifying runtime image", "language", lang, "image", spec.Image)
		var err error
		if spec.Image, err = s.ensureImage(ctx, lang, spec); err != nil {
			slog.Error("Failed to ensure runtime image", "language", lang, "error", err)
			verifyErrors = append(verifyErrors, lang+": "+err.Error())
			continue
		}
		if spec.HealthCheck == "" {
			continue
		}
		if err := s.runHealthCheck(ctx, lang, spec); err != nil {
			slog.Error("Runtime health check failed", "language", lang, "error", err)
			verifyErrors = append(verifyErrors, lang+": "+err.Error())
		}
	}
	if len(verifyErrors) > 0 {
		return errors.New("runtime verification failed: " + strings.Join(verifyErrors, "; "))
	}
	return nil
}

func makeTarArchive(filename string, fileContent string, extraFiles map[string]string) (io.Reader, error) {
	buf := new(bytes.Buffer)
	tw := tar.NewWriter(buf)

	if fileContent != "" && filename != "" {
		hdr := &tar.Header{
			Name: filename,
			Mode: 0644,
			Size: int64(len(fileContent)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if _, err := tw.Write([]byte(fileContent)); err != nil {
			return nil, err
		}
	}

	for name, content := range extraFiles {
		hdr := &tar.Header{
			Name: name,
			Mode: 0644,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			return nil, err
		}
	}

	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf, nil
}

// buildExecutionCmd returns the shell command that compiles (if needed) and
// runs the submitted code. Shared by the create-per-run path and the warm
// pool exec path so both behave identically.
func (s *DockerSandbox) buildExecutionCmd(spec LanguageSpec) string {
	if spec.CompileCommand != "" {
		return spec.CompileCommand + " && " + spec.RunCommand
	}
	return spec.RunCommand
}

// buildHostConfig assembles the hardened HostConfig applied to every sandbox
// container. It is shared verbatim by the create-per-run path and the warm
// pool so pooled containers keep ALL hardening (no network, cap-drop ALL,
// no-new-privileges, memory/CPU/pids limits, optional readonly rootfs+tmpfs).
func (s *DockerSandbox) buildHostConfig(spec LanguageSpec) *container.HostConfig {
	memoryLimit, err := units.RAMInBytes(s.cfg.DockerMemoryLimit)
	if err != nil || memoryLimit <= 0 {
		memoryLimit = 128 * 1024 * 1024
	}
	if spec.MemoryMB > 0 {
		memoryLimit = spec.MemoryMB * 1024 * 1024
	}

	hostConfig := &container.HostConfig{
		Resources: container.Resources{
			Memory: memoryLimit,
			// Without this Docker allows the same amount again as swap.
			MemorySwap:     memoryLimit,
			CPUPeriod:      s.cfg.DockerCPUPeriod,
			CPUQuota:       s.cfg.DockerCPUQuota,
			PidsLimit:      int64Ptr(s.cfg.DockerPidsLimit),
			OomKillDisable: boolPtr(false),
			// Docker's default can be a billion. Some runtimes, such as Erlang
			// on Alpine, loop over every possible descriptor when they start.
			Ulimits: []*container.Ulimit{{Name: "nofile", Soft: 1024, Hard: 1024}},
		},
		NetworkMode:    "none",
		CapDrop:        strslice.StrSlice{"ALL"},
		SecurityOpt:    []string{"no-new-privileges"},
		ReadonlyRootfs: s.cfg.DockerReadonlyRootfs,
	}

	if s.cfg.DockerReadonlyRootfs {
		hostConfig.Tmpfs = map[string]string{
			"/tmp": fmt.Sprintf("rw,size=%dm", s.cfg.DockerTmpfsSizeMB),
		}
	}

	if s.cfg.DockerRuntime != "" {
		hostConfig.Runtime = s.cfg.DockerRuntime
	}

	return hostConfig
}

func (s *DockerSandbox) Run(ctx context.Context, job *models.Job) (*models.ExecutionResult, error) {
	spec, exists := s.languages[job.Language]
	if !exists {
		return nil, errors.New("unsupported language: " + job.Language)
	}

	var err error
	if spec.Image, err = s.ensureImage(ctx, job.Language, spec); err != nil {
		return nil, err
	}

	executionCmd := s.buildExecutionCmd(spec)

	// OPT-IN warm pool path (WARM_POOL_ENABLED). Default is nil -> unchanged
	// create-per-run path below.
	if s.pool != nil {
		return s.runPooled(ctx, job, spec, executionCmd)
	}

	containerConfig := &container.Config{
		Image:        spec.Image,
		Cmd:          []string{"sh", "-c", executionCmd},
		OpenStdin:    true,
		StdinOnce:    true,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		WorkingDir:   "/app",
	}

	hostConfig := s.buildHostConfig(spec)

	name := containerName(job.ID)
	resp, err := s.cli.ContainerCreate(ctx, containerConfig, hostConfig, nil, nil, name)
	if err != nil {
		// Docker may have created it after we stopped waiting.
		_ = s.cli.ContainerRemove(context.Background(), name, container.RemoveOptions{Force: true})
		return nil, err
	}
	containerID := resp.ID
	defer func() {
		_ = s.cli.ContainerRemove(context.Background(), containerID, container.RemoveOptions{Force: true})
	}()

	tarReader, err := makeTarArchive(spec.Filename, job.Code, job.Files)
	if err != nil {
		return nil, err
	}
	err = s.cli.CopyToContainer(ctx, containerID, "/app", tarReader, container.CopyToContainerOptions{})
	if err != nil {
		return nil, err
	}

	attachResp, err := s.cli.ContainerAttach(ctx, containerID, container.AttachOptions{
		Stream: true,
		Stdin:  true,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		return nil, err
	}
	defer attachResp.Close()

	startTime := time.Now()
	err = s.cli.ContainerStart(ctx, containerID, container.StartOptions{})
	if err != nil {
		return nil, err
	}

	var maxMemory atomic.Uint64
	statsResp, statsErr := s.cli.ContainerStats(ctx, containerID, true)
	if statsErr == nil {
		go func() {
			defer statsResp.Body.Close()
			decoder := json.NewDecoder(statsResp.Body)
			for {
				var stat struct {
					MemoryStats struct {
						Usage uint64 `json:"usage"`
					} `json:"memory_stats"`
				}
				if err := decoder.Decode(&stat); err != nil {
					break
				}
				if stat.MemoryStats.Usage > maxMemory.Load() {
					maxMemory.Store(stat.MemoryStats.Usage)
				}
			}
		}()
	}

	stdoutBuf := newCappedBuffer(int(s.cfg.MaxOutputBytes))
	stderrBuf := newCappedBuffer(int(s.cfg.MaxOutputBytes))
	outputDone := make(chan error, 1)

	// Always close stdin, or a program that reads it waits until the timeout.
	go func() {
		_, _ = io.WriteString(attachResp.Conn, job.Stdin)
		_ = attachResp.CloseWrite()
	}()

	go func() {
		_, err := stdcopy.StdCopy(stdoutBuf, stderrBuf, attachResp.Reader)
		outputDone <- err
	}()

	statusCh, errCh := s.cli.ContainerWait(ctx, containerID, container.WaitConditionNotRunning)

	timer := time.NewTimer(job.Timeout)
	defer timer.Stop()

	var waitStatus container.WaitResponse
	select {
	case <-timer.C:
		_ = s.cli.ContainerKill(context.Background(), containerID, "KILL")
		waitBriefly(outputDone)
		return timeoutResult(job, stdoutBuf, stderrBuf, time.Since(startTime)), nil
	case err := <-errCh:
		return nil, err
	case waitStatus = <-statusCh:
	}

	<-outputDone
	duration := time.Since(startTime)

	inspect, err := s.cli.ContainerInspect(ctx, containerID)
	if err != nil {
		return nil, err
	}

	isOom := inspect.State.OOMKilled

	return &models.ExecutionResult{
		ID:              job.ID,
		Stdout:          stdoutBuf.String(),
		Stderr:          stderrBuf.String(),
		ExitCode:        int(waitStatus.StatusCode),
		TimeUsed:        duration,
		OOM:             isOom,
		Timeout:         false,
		MemoryUsed:      int64(maxMemory.Load()),
		OutputTruncated: stdoutBuf.Truncated() || stderrBuf.Truncated(),
	}, nil
}

func containerName(id string) string { return "cee-" + id }

// timeoutResult keeps whatever the program printed before it was stopped.
func timeoutResult(job *models.Job, stdout, stderr *cappedBuffer, elapsed time.Duration) *models.ExecutionResult {
	return &models.ExecutionResult{
		ID:              job.ID,
		Stdout:          stdout.String(),
		Stderr:          stderr.String(),
		ExitCode:        -1,
		TimeUsed:        elapsed,
		Timeout:         true,
		OutputTruncated: stdout.Truncated() || stderr.Truncated(),
	}
}

// waitBriefly lets the last output of a killed program arrive.
func waitBriefly(done <-chan error) {
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

func boolPtr(b bool) *bool    { return &b }
func int64Ptr(i int64) *int64 { return &i }

// cappedBuffer keeps the first limit bytes and drops the rest. It is locked
// because a timed-out job reads it while output may still be arriving.
type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newCappedBuffer(limit int) *cappedBuffer {
	return &cappedBuffer{limit: limit}
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if remaining := c.limit - c.buf.Len(); len(p) > remaining {
		c.truncated = true
		c.buf.Write(p[:remaining])
	} else {
		c.buf.Write(p)
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *cappedBuffer) Truncated() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.truncated
}

// ensureImage makes the language's image available and returns the one to run.
func (s *DockerSandbox) ensureImage(ctx context.Context, language string, spec LanguageSpec) (string, error) {
	if err := s.ensurePulled(ctx, language, spec.Image); err != nil {
		return "", err
	}
	if spec.PrepareCommand == "" {
		return spec.Image, nil
	}

	sum := sha256.Sum256([]byte(spec.Image + "\x00" + spec.PrepareCommand))
	prepared := fmt.Sprintf("cee-prepared-%s:%x", language, sum[:6])
	s.prepareMu.Lock()
	defer s.prepareMu.Unlock()
	if s.isVerified(prepared) {
		return prepared, nil
	}
	if _, _, err := s.cli.ImageInspectWithRaw(ctx, prepared); err != nil {
		slog.Info("Preparing image", "language", language, "image", prepared)
		if err := s.prepareImage(ctx, spec, prepared); err != nil {
			return "", fmt.Errorf("prepare %s image: %w", language, err)
		}
	}
	s.markVerified(prepared)
	return prepared, nil
}

// prepareImage runs spec.PrepareCommand in a container without a network and
// saves the result. The command comes from languages.json, not from a job, so
// it may use more CPU and memory than one.
func (s *DockerSandbox) prepareImage(ctx context.Context, spec LanguageSpec, tag string) error {
	resp, err := s.cli.ContainerCreate(ctx, &container.Config{
		Image:      spec.Image,
		Cmd:        []string{"sh", "-c", spec.PrepareCommand},
		WorkingDir: "/app",
	}, &container.HostConfig{NetworkMode: "none"}, nil, nil, containerName("prepare-"+rand.Text()))
	if err != nil {
		return err
	}
	defer func() {
		_ = s.cli.ContainerRemove(context.Background(), resp.ID, container.RemoveOptions{Force: true})
	}()
	if err := s.cli.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		return err
	}
	statusCh, errCh := s.cli.ContainerWait(ctx, resp.ID, container.WaitConditionNotRunning)
	select {
	case err := <-errCh:
		return err
	case status := <-statusCh:
		if status.StatusCode != 0 {
			return fmt.Errorf("command exited with code %d", status.StatusCode)
		}
	}
	_, err = s.cli.ContainerCommit(ctx, resp.ID, container.CommitOptions{Reference: tag})
	return err
}

func (s *DockerSandbox) ensurePulled(ctx context.Context, language string, imageName string) error {
	if s.isVerified(imageName) {
		return nil
	}

	_, _, err := s.cli.ImageInspectWithRaw(ctx, imageName)
	if err == nil {
		s.markVerified(imageName)
		return nil
	}

	slog.Info("Pulling missing Docker image", "language", language, "image", imageName)
	reader, pullErr := s.cli.ImagePull(ctx, imageName, image.PullOptions{})
	if pullErr != nil {
		return pullErr
	}
	defer reader.Close()

	if _, copyErr := io.Copy(io.Discard, reader); copyErr != nil {
		return copyErr
	}
	s.markVerified(imageName)
	return nil
}

func (s *DockerSandbox) runHealthCheck(ctx context.Context, language string, spec LanguageSpec) error {
	containerConfig := &container.Config{
		Image:      spec.Image,
		Cmd:        []string{"sh", "-lc", spec.HealthCheck},
		WorkingDir: "/app",
	}

	resp, err := s.cli.ContainerCreate(ctx, containerConfig, s.buildHostConfig(spec), nil, nil, "")
	if err != nil {
		return err
	}
	containerID := resp.ID
	defer func() {
		_ = s.cli.ContainerRemove(context.Background(), containerID, container.RemoveOptions{Force: true})
	}()

	if err := s.cli.ContainerStart(ctx, containerID, container.StartOptions{}); err != nil {
		return err
	}

	statusCh, errCh := s.cli.ContainerWait(ctx, containerID, container.WaitConditionNotRunning)
	select {
	case err := <-errCh:
		if err != nil {
			return err
		}
	case status := <-statusCh:
		if status.StatusCode != 0 {
			return fmt.Errorf("health check exited with code %d", status.StatusCode)
		}
	case <-ctx.Done():
		return ctx.Err()
	}

	return nil
}
