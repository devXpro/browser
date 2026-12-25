package contract

import (
	"errors"
	"fmt"
	"maps"
	"slices"
)

// WorkerSizes are a worker's resources with the defaults filled in, as the deployer gives them.
type WorkerSizes struct {
	MemoryBytes int64
	CPUs        float64
	PIDs        int
	ShmBytes    int64
	TmpfsBytes  int64
}

// Sizes returns w's resources with the defaults filled in, or the first rule of Validate they break.
func (w Worker) Sizes() (WorkerSizes, error) {
	out := WorkerSizes{MemoryBytes: DefaultMemoryBytes, CPUs: DefaultCPUs, PIDs: DefaultPIDs,
		ShmBytes: WorkerDefaultShmBytes, TmpfsBytes: WorkerDefaultTmpfsBytes}
	if w.Limits.Memory != "" {
		n, err := MemoryBytes(w.Limits.Memory)
		if err != nil {
			return out, fmt.Errorf("limits.memory: %w", err)
		}
		if n <= 0 || n > WorkerMaxMemoryBytes {
			return out, errors.New("limits.memory must be above 0 and at most 4g")
		}
		out.MemoryBytes = n
	}
	switch {
	case w.Limits.CPUs < 0 || w.Limits.CPUs > WorkerMaxCPUs:
		return out, fmt.Errorf("limits.cpus must be 0 (the default of %g) up to %g", DefaultCPUs, WorkerMaxCPUs)
	case w.Limits.CPUs > 0:
		out.CPUs = w.Limits.CPUs
	}
	switch {
	case w.Limits.PIDs < 0 || w.Limits.PIDs > WorkerMaxPIDs:
		return out, fmt.Errorf("limits.pids must be 0 (the default of %d) up to %d", DefaultPIDs, WorkerMaxPIDs)
	case w.Limits.PIDs > 0:
		out.PIDs = w.Limits.PIDs
	}
	var err error
	if out.ShmBytes, err = workerSize("shm", w.Shm, WorkerDefaultShmBytes, WorkerMinShmBytes, WorkerMaxShmBytes,
		"64m", "2g"); err != nil {
		return out, err
	}
	if out.TmpfsBytes, err = workerSize("tmpfs", w.Tmpfs, WorkerDefaultTmpfsBytes, WorkerMinTmpfsBytes,
		WorkerMaxTmpfsBytes, "64m", "8g"); err != nil {
		return out, err
	}
	return out, nil
}

// workerSize parses a size field of a worker: def when empty, else between lo and hi (named loName and hiName).
func workerSize(field, s string, def, lo, hi int64, loName, hiName string) (int64, error) {
	if s == "" {
		return def, nil
	}
	n, err := MemoryBytes(s)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", field, err)
	}
	if n < lo || n > hi {
		return 0, fmt.Errorf("%s must be %s to %s", field, loName, hiName)
	}
	return n, nil
}

// validateWorkers checks Manifest.Workers: at most WorkerMaxKinds kinds, each with a process's name and command, a
// max of 1 to WorkerMaxPerKind and sizes within the caps of Worker.Sizes.
func validateWorkers(ps *problems, m Manifest) {
	if len(m.Workers) > WorkerMaxKinds {
		ps.add("workers", "workers", "at most %d kinds of workers, got %d", WorkerMaxKinds, len(m.Workers))
	}
	for _, name := range slices.Sorted(maps.Keys(m.Workers)) {
		w, field := m.Workers[name], "workers."+name
		if !reProcess.MatchString(name) {
			ps.add("worker.name", field, "the name must match %s", reProcess)
		}
		if len(w.Command) == 0 || w.Command[0] == "" {
			ps.add("worker.command", field+".command", "must not be empty")
		}
		if w.Max < 1 || w.Max > WorkerMaxPerKind {
			ps.add("worker.max", field+".max", "must be 1-%d, got %d", WorkerMaxPerKind, w.Max)
		}
		validateWorkerSizes(ps, field, w)
	}
}

// validateWorkersRequests checks that a module with workers declares requests: it asks for its workers over the
// request channel (OpWorkersCreate), which the hub opens only to a module that declares it.
func validateWorkersRequests(ps *problems, m Manifest) {
	if len(m.Workers) > 0 && !m.Requests {
		ps.add("workers.requests", "requests", "must be true with workers: a module asks for its workers over the "+
			"request channel")
	}
}

// validateWorkerSizes reports each size of w that breaks its rule, with the field it is in.
func validateWorkerSizes(ps *problems, field string, w Worker) {
	if w.Limits.Memory != "" {
		if _, err := (Worker{Limits: Limits{Memory: w.Limits.Memory}}).Sizes(); err != nil {
			ps.add("worker.limits", field+".limits.memory", "%v", err)
		}
	}
	if _, err := (Worker{Limits: Limits{CPUs: w.Limits.CPUs}}).Sizes(); err != nil {
		ps.add("worker.limits", field+".limits.cpus", "%v", err)
	}
	if _, err := (Worker{Limits: Limits{PIDs: w.Limits.PIDs}}).Sizes(); err != nil {
		ps.add("worker.limits", field+".limits.pids", "%v", err)
	}
	if _, err := (Worker{Shm: w.Shm}).Sizes(); err != nil {
		ps.add("worker.shm", field+".shm", "%v", err)
	}
	if _, err := (Worker{Tmpfs: w.Tmpfs}).Sizes(); err != nil {
		ps.add("worker.tmpfs", field+".tmpfs", "%v", err)
	}
}
