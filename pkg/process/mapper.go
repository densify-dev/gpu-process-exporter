// SPDX-License-Identifier: Apache-2.0

// Package process implements the mapping between host PIDs to a namespace-pod-container tuple
package process

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/densify-dev/gpu-process-exporter/pkg/config"
	"github.com/densify-dev/gpu-process-exporter/pkg/model"
	"k8s.io/apimachinery/pkg/types"
)

const (
	mpsServerBinaryName = "nvidia-cuda-mps-server"
	mpsTaskCommPrefix   = "nvidia-cuda-mps"
	deletedExeSuffix    = " (deleted)"
	maxCmdlineReadBytes = 512
	maxCommReadBytes    = 64
	seqRefreshInterval  = 16
)

var errNonK8sCgroup = errors.New("pod UIDs map is empty")

type ProcessIdentity int

const (
	ProcessIdentityUnknown ProcessIdentity = iota
	ProcessIdentityRegular
	ProcessIdentityMpsServer
)

type Mapper struct {
	cfg             *config.Config
	mu              sync.RWMutex
	pidToContainer  map[model.Pid]cachedContainerKey
	pidToIdentity   map[model.Pid]cachedProcessIdentity
	containerToPids map[model.GpuContainerKey]map[model.Pid]bool
}

type cachedContainerKey struct {
	key         model.GpuContainerKey
	inode       uint64
	nonK8s      bool
	lastSeenSeq uint64
}

type cachedProcessIdentity struct {
	identity    ProcessIdentity
	inode       uint64
	lastSeenSeq uint64
}

func NewMapper(cfg *config.Config) *Mapper {
	return &Mapper{
		cfg:             cfg,
		pidToContainer:  make(map[model.Pid]cachedContainerKey),
		pidToIdentity:   make(map[model.Pid]cachedProcessIdentity),
		containerToPids: make(map[model.GpuContainerKey]map[model.Pid]bool),
	}
}

func (m *Mapper) procPidPath(pid model.Pid, suffix string) string {
	base := m.cfg.HostProcMountPoint
	buf := make([]byte, 0, len(base)+1+20+len(suffix))
	buf = append(buf, base...)
	buf = append(buf, '/')
	buf = strconv.AppendUint(buf, uint64(pid), 10)
	buf = append(buf, suffix...)
	return string(buf)
}

func (m *Mapper) GetContainerKey(pid model.Pid) (gck *model.GpuContainerKey, err error) {
	if m == nil {
		return nil, fmt.Errorf("mapper is nil")
	}

	var inode uint64
	var inodeFound, hit bool
	if gck, inode, inodeFound, hit, err = m.getCachedContainerKey(pid, 0); err != nil || hit {
		return gck, err
	}

	if !inodeFound {
		inode, err = m.processInode(pid)
	}
	if err != nil {
		return nil, err
	}

	return m.loadAndCacheContainerKey(pid, inode, 0)
}

// ResolvePid resolves both the Kubernetes container key (nil for non-Kubernetes processes)
// and ProcessIdentity for pid while performing only a single /proc/<pid> stat on cache hit.
func (m *Mapper) ResolvePid(
	pid model.Pid,
	pollSeq uint64,
) (gck *model.GpuContainerKey, identity ProcessIdentity, err error) {
	if m == nil || m.cfg == nil {
		return nil, ProcessIdentityUnknown, fmt.Errorf("mapper or its config is nil")
	}

	inode, err := m.processInode(pid)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			m.evictPid(pid)
			return nil, ProcessIdentityUnknown, nil
		}
		return nil, ProcessIdentityUnknown, err
	}

	ckValid, idValid, needTouch, cachedKey, cachedID := m.lookupCachedLocked(pid, inode, pollSeq)
	if ckValid && idValid {
		if needTouch {
			m.touchCachedSeq(pid, inode, pollSeq)
		}
		if !cachedKey.nonK8s {
			keyCopy := cachedKey.key
			gck = &keyCopy
		}
		return gck, cachedID, nil
	}

	if ckValid {
		if !cachedKey.nonK8s {
			keyCopy := cachedKey.key
			gck = &keyCopy
		}
	} else {
		gck, err = m.loadAndCacheContainerKey(pid, inode, pollSeq)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				m.evictPid(pid)
				return nil, ProcessIdentityUnknown, nil
			}
			return nil, ProcessIdentityUnknown, err
		}
	}

	if idValid {
		identity = cachedID
	} else {
		identity = m.loadAndCacheIdentity(pid, inode, pollSeq)
	}
	return gck, identity, nil
}

func (m *Mapper) lookupCachedLocked(
	pid model.Pid,
	inode uint64,
	pollSeq uint64,
) (ckValid, idValid, needTouch bool, ck cachedContainerKey, id ProcessIdentity) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if c, ok := m.pidToContainer[pid]; ok && c.inode == inode {
		ckValid = true
		ck = c
		if pollSeq > c.lastSeenSeq && pollSeq-c.lastSeenSeq >= seqRefreshInterval {
			needTouch = true
		}
	}
	if p, ok := m.pidToIdentity[pid]; ok && p.inode == inode {
		idValid = true
		id = p.identity
		if pollSeq > p.lastSeenSeq && pollSeq-p.lastSeenSeq >= seqRefreshInterval {
			needTouch = true
		}
	}
	return
}

func (m *Mapper) touchCachedSeq(pid model.Pid, inode, pollSeq uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.pidToContainer[pid]; ok && c.inode == inode {
		c.lastSeenSeq = pollSeq
		m.pidToContainer[pid] = c
	}
	if p, ok := m.pidToIdentity[pid]; ok && p.inode == inode {
		p.lastSeenSeq = pollSeq
		m.pidToIdentity[pid] = p
	}
}

func (m *Mapper) evictPid(pid model.Pid) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removeCachedPidLocked(pid)
}

func (m *Mapper) loadAndCacheContainerKey(
	pid model.Pid,
	inode uint64,
	pollSeq uint64,
) (*model.GpuContainerKey, error) {
	gck, parseErr := m.parseCgroupFile(pid)
	nonK8s := false
	if parseErr != nil {
		if !errors.Is(parseErr, errNonK8sCgroup) {
			return nil, parseErr
		}
		nonK8s = true
	}

	if currentInode, inodeErr := m.processInode(pid); inodeErr != nil {
		return nil, inodeErr
	} else if currentInode != inode {
		return nil, fmt.Errorf("pid %d changed while mapping container key", pid)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureMapsLocked()
	if cached, found := m.pidToContainer[pid]; found {
		if cached.inode == inode {
			if cached.nonK8s {
				return nil, nil
			}
			keyCopy := cached.key
			return &keyCopy, nil
		}
		m.removeCachedPidLocked(pid)
	}
	if nonK8s {
		m.pidToContainer[pid] = cachedContainerKey{
			inode:       inode,
			nonK8s:      true,
			lastSeenSeq: pollSeq,
		}
		return nil, nil
	}
	m.pidToContainer[pid] = cachedContainerKey{
		key:         *gck,
		inode:       inode,
		lastSeenSeq: pollSeq,
	}
	m.addReverseMappingLocked(*gck, pid)
	return gck, nil
}

func (m *Mapper) getCachedContainerKey(
	pid model.Pid,
	pollSeq uint64,
) (gck *model.GpuContainerKey, inode uint64, inodeFound, hit bool, err error) {
	m.mu.RLock()
	cached, found := m.pidToContainer[pid]
	m.mu.RUnlock()
	if !found {
		return nil, 0, false, false, nil
	}

	if inode, err = m.processInode(pid); err != nil {
		return nil, 0, false, false, err
	}
	inodeFound = true
	if inode == cached.inode {
		if pollSeq > cached.lastSeenSeq && pollSeq-cached.lastSeenSeq >= seqRefreshInterval {
			m.touchCachedSeq(pid, inode, pollSeq)
		}
		if !cached.nonK8s {
			keyCopy := cached.key
			gck = &keyCopy
		}
		return gck, inode, true, true, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if current, ok := m.pidToContainer[pid]; ok && current.inode == cached.inode {
		m.removeCachedPidLocked(pid)
	}
	return nil, inode, true, false, nil
}

func (m *Mapper) processInode(pid model.Pid) (ino uint64, err error) {
	if m == nil || m.cfg == nil {
		return 0, fmt.Errorf("mapper or its config is nil")
	}
	info, err := os.Stat(m.procPidPath(pid, ""))
	if err != nil {
		return 0, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("unexpected stat type %T", info.Sys())
	}
	return stat.Ino, nil
}

func (m *Mapper) ensureMapsLocked() {
	if m.pidToContainer == nil {
		m.pidToContainer = make(map[model.Pid]cachedContainerKey)
	}
	if m.pidToIdentity == nil {
		m.pidToIdentity = make(map[model.Pid]cachedProcessIdentity)
	}
	if m.containerToPids == nil {
		m.containerToPids = make(map[model.GpuContainerKey]map[model.Pid]bool)
	}
}

func (m *Mapper) addReverseMappingLocked(gck model.GpuContainerKey, pid model.Pid) {
	pids := m.containerToPids[gck]
	if pids == nil {
		pids = make(map[model.Pid]bool)
		m.containerToPids[gck] = pids
	}
	pids[pid] = true
}

func (m *Mapper) removeCachedPidLocked(pid model.Pid) {
	delete(m.pidToIdentity, pid)
	cached, ok := m.pidToContainer[pid]
	if !ok {
		return
	}
	delete(m.pidToContainer, pid)
	if !cached.nonK8s {
		if pids := m.containerToPids[cached.key]; pids != nil {
			delete(pids, pid)
			if len(pids) == 0 {
				delete(m.containerToPids, cached.key)
			}
		}
	}
}

// GetProcessIdentity classifies a host PID with (pid, inode) verification using
// /proc/<pid>/exe, a bounded prefix read of /proc/<pid>/cmdline, and /proc/<pid>/comm
// disambiguation for exiting zombie processes whose cmdline is empty.
func (m *Mapper) GetProcessIdentity(pid model.Pid) ProcessIdentity {
	if m == nil || m.cfg == nil {
		return ProcessIdentityUnknown
	}
	inode, err := m.processInode(pid)
	if err != nil {
		return ProcessIdentityUnknown
	}

	m.mu.RLock()
	cached, found := m.pidToIdentity[pid]
	m.mu.RUnlock()
	if found && cached.inode == inode {
		return cached.identity
	}

	return m.loadAndCacheIdentity(pid, inode, 0)
}

func (m *Mapper) loadAndCacheIdentity(pid model.Pid, inode, pollSeq uint64) ProcessIdentity {
	identity := m.classifyPidFiles(pid)
	if identity == ProcessIdentityUnknown {
		return ProcessIdentityUnknown
	}

	if currentInode, inodeErr := m.processInode(pid); inodeErr != nil || currentInode != inode {
		return ProcessIdentityUnknown
	}

	m.mu.Lock()
	m.ensureMapsLocked()
	m.pidToIdentity[pid] = cachedProcessIdentity{
		identity:    identity,
		inode:       inode,
		lastSeenSeq: pollSeq,
	}
	m.mu.Unlock()
	return identity
}

func (m *Mapper) classifyPidFiles(pid model.Pid) ProcessIdentity {
	// 1. Prefer /proc/<pid>/exe symlink when readable (immune to setproctitle and large argv).
	if exeTarget, err := os.Readlink(m.procPidPath(pid, "/exe")); err == nil {
		exeTarget = strings.TrimSuffix(strings.TrimSpace(exeTarget), deletedExeSuffix)
		base := filepath.Base(exeTarget)
		if base != "" && base != "." && base != "/" {
			if base == mpsServerBinaryName {
				return ProcessIdentityMpsServer
			}
			return ProcessIdentityRegular
		}
	}

	// 2. Bounded stack read of /proc/<pid>/cmdline argv[0].
	argv0, cmdlineEmpty, cmdlineReadOK := m.readBoundedArgv0(pid)
	if cmdlineReadOK && !cmdlineEmpty {
		if filepath.Base(argv0) == mpsServerBinaryName {
			return ProcessIdentityMpsServer
		}
		return ProcessIdentityRegular
	}

	// 3. Linux zombie (Z) tasks release mm_struct so /cmdline reads 0 bytes while /comm remains.
	// TASK_COMM_LEN truncates to 15 chars ("nvidia-cuda-mps" for both -server and -control);
	// any non-empty comm without that prefix is guaranteed NOT to be nvidia-cuda-mps-server.
	if cmdlineReadOK && cmdlineEmpty {
		if comm := m.readBoundedComm(pid); comm != "" && !strings.HasPrefix(comm, mpsTaskCommPrefix) {
			return ProcessIdentityRegular
		}
	}
	return ProcessIdentityUnknown
}

func (m *Mapper) readBoundedArgv0(pid model.Pid) (argv0 string, empty, ok bool) {
	f, err := os.Open(m.procPidPath(pid, "/cmdline"))
	if err != nil {
		return "", false, false
	}
	defer func() { _ = f.Close() }()

	var buf [maxCmdlineReadBytes]byte
	n, readErr := io.ReadFull(f, buf[:])
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return "", false, false
	}
	if n == 0 {
		return "", true, true
	}
	raw := buf[:n]
	if idx := bytes.IndexByte(raw, 0); idx >= 0 {
		raw = raw[:idx]
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "", true, true
	}
	return trimmed, false, true
}

func (m *Mapper) readBoundedComm(pid model.Pid) string {
	f, err := os.Open(m.procPidPath(pid, "/comm"))
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()

	var buf [maxCommReadBytes]byte
	n, readErr := io.ReadFull(f, buf[:])
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return ""
	}
	return strings.TrimSpace(string(buf[:n]))
}

// PruneStalePids bounds PID cache growth across untracked pods, host processes, and MPS daemons
// by evicting entries untouched for more than maxIdlePolls (or whose /proc/<pid> inode vanished).
func (m *Mapper) PruneStalePids(currentSeq, maxIdlePolls uint64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	for pid, entry := range m.pidToContainer {
		if isSeqStale(currentSeq, entry.lastSeenSeq, maxIdlePolls) {
			m.removeCachedPidLocked(pid)
		}
	}
	for pid, entry := range m.pidToIdentity {
		if isSeqStale(currentSeq, entry.lastSeenSeq, maxIdlePolls) {
			m.removeCachedPidLocked(pid)
		}
	}
}

func isSeqStale(currentSeq, lastSeenSeq, maxIdlePolls uint64) bool {
	return currentSeq > lastSeenSeq && currentSeq-lastSeenSeq > maxIdlePolls
}

// CachedPidCount returns the distinct cached PID count across container and identity maps.
func (m *Mapper) CachedPidCount() int {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	seen := make(map[model.Pid]struct{}, len(m.pidToContainer)+len(m.pidToIdentity))
	for pid := range m.pidToContainer {
		seen[pid] = struct{}{}
	}
	for pid := range m.pidToIdentity {
		seen[pid] = struct{}{}
	}
	return len(seen)
}

func (m *Mapper) RemoveContainerKeys(gcks ...*model.GpuContainerKey) {
	if m != nil && len(gcks) > 0 {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.ensureMapsLocked()
		for _, gck := range gcks {
			if gck != nil {
				for pid := range m.containerToPids[*gck] {
					m.removeCachedPidLocked(pid)
				}
			}
		}
	}
}

func (m *Mapper) Clear() {
	if m != nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.pidToContainer = make(map[model.Pid]cachedContainerKey)
		m.pidToIdentity = make(map[model.Pid]cachedProcessIdentity)
		m.containerToPids = make(map[model.GpuContainerKey]map[model.Pid]bool)
	}
}

const (
	// Matches Kubernetes cgroup paths in the form:
	// pod<UID>.slice/<runtime>-<ContainerID>.scope
	// where the pod UID may use either '_' or '-' separators.
	podUidContainerIdRegex = `pod([a-f0-9]{8}(?:[-_][a-f0-9]{4}){3}` +
		`[-_][a-f0-9]{12})\.slice/(?:crio|cri-containerd)-` +
		`([a-f0-9]{64})\.scope(?:$|\s)`
)

var podRegex = regexp.MustCompile(podUidContainerIdRegex)

func (m *Mapper) parseCgroupFile(pid model.Pid) (gck *model.GpuContainerKey, err error) {
	if m == nil || m.cfg == nil {
		return nil, fmt.Errorf("mapper or its config is nil")
	}
	cgroupFile, err := os.Open(m.procPidPath(pid, "/cgroup"))
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = cgroupFile.Close()
	}()
	// cgroup v2 has one line, while cgroup v1 has multiple lines;
	// in both cases we can apply the same regex to find the pod UID and container ID
	podUids := make(map[string]bool)
	containerIds := make(map[string]bool)
	scanner := bufio.NewScanner(cgroupFile)
	for scanner.Scan() {
		line := scanner.Text()
		if matches := podRegex.FindStringSubmatch(line); len(matches) >= 3 {
			podUids[strings.ReplaceAll(matches[1], "_", "-")] = true
			containerIds[matches[2]] = true
		}
	}
	if err = scanner.Err(); err != nil {
		return nil, err
	}
	if len(podUids) == 0 && len(containerIds) == 0 {
		return nil, errNonK8sCgroup
	}
	if err = validateMap(podUids, "pod UIDs"); err != nil {
		return nil, err
	}
	if err = validateMap(containerIds, "container IDs"); err != nil {
		return nil, err
	}
	gck = &model.GpuContainerKey{}
	for podUid := range podUids {
		gck.PodUid = types.UID(podUid)
	}
	for containerId := range containerIds {
		gck.ContainerId = containerId
	}
	return gck, nil
}

func validateMap(m map[string]bool, name string) error {
	switch len(m) {
	case 0:
		return fmt.Errorf("%s map is empty", name)
	case 1:
		return nil
	default:
		return fmt.Errorf("%s map has multiple entries, expected only one", name)
	}
}
