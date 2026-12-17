// Package gobuildinfoprocessor names the commit and repository of profiled Go programs.
//
// `go build` writes both into the program, so Go services need no setup for the profiling UI to
// link a line to its source. Values the app, a pod annotation or a variable has set are kept.
//
// It also gives every process of a report its own time, see separateInTime, and names the frames
// the profiler could not name, see nameUnnamedFrames.
package gobuildinfoprocessor

import (
	"context"
	"debug/buildinfo"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/consumer/xconsumer"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pprofile"
	"go.opentelemetry.io/collector/processor"
	"go.opentelemetry.io/collector/processor/processorhelper/xprocessorhelper"
	"go.opentelemetry.io/collector/processor/xprocessor"
)

const (
	pidAttribute = "process.pid"
	// The label names that Pyroscope and Grafana look for.
	commitAttribute     = "service_git_ref"
	repositoryAttribute = "service_repository"

	// maxKnownPrograms bounds the memory of a node that keeps starting new programs.
	maxKnownPrograms = 4096

	unknownFrameName = "[unknown]"
)

// source is what a program was built from. Its fields are empty when that is not known.
type source struct {
	commit, repository string
}

// config has no settings.
type config struct{}

// NewFactory creates the factory of the go_build_info processor.
func NewFactory() processor.Factory {
	return xprocessor.NewFactory(
		component.MustNewType("go_build_info"),
		func() component.Config { return &config{} },
		xprocessor.WithProfiles(createProfiles, component.StabilityLevelDevelopment),
	)
}

func createProfiles(ctx context.Context, settings processor.Settings, cfg component.Config, next xconsumer.Profiles) (xprocessor.Profiles, error) {
	reader := &programReader{sources: map[programID]source{}}
	return xprocessorhelper.NewProfiles(ctx, settings, cfg, next, reader.processProfiles)
}

// programReader reads each program file once.
type programReader struct {
	mu      sync.Mutex
	sources map[programID]source
}

func (r *programReader) processProfiles(_ context.Context, profiles pprofile.Profiles) (pprofile.Profiles, error) {
	if err := nameUnnamedFrames(profiles.Dictionary()); err != nil {
		return profiles, err
	}
	for _, resourceProfiles := range profiles.ResourceProfiles().All() {
		attributes := resourceProfiles.Resource().Attributes()
		pid, ok := attributes.Get(pidAttribute)
		if !ok {
			continue
		}
		separateInTime(resourceProfiles, pid.Int())
		program := r.sourceOfProcess(pid.Int())
		setIfMissing(attributes, commitAttribute, program.commit)
		setIfMissing(attributes, repositoryAttribute, program.repository)
	}
	return profiles, nil
}

// separateInTime adds the process number to the time of its profiles, in nanoseconds. The profiler
// gives all processes of a report the same time, and Pyroscope keeps one of several profiles that
// have the same labels and time: 20% of Chrome's CPU was left. Linux numbers processes up to 2^22, so
// a profile moves by 4 ms at most. A repeated upload stays an exact copy, which has to be dropped.
func separateInTime(resourceProfiles pprofile.ResourceProfiles, pid int64) {
	for _, scopeProfiles := range resourceProfiles.ScopeProfiles().All() {
		for _, profile := range scopeProfiles.Profiles().All() {
			profile.SetTime(profile.Time() + pcommon.Timestamp(pid))
		}
	}
}

// nameUnnamedFrames gives a frame without function, address and mapping the function
// unknownFrameName. The profiler sends JavaScript frames it cannot name that way, and Pyroscope drops
// every sample that has one: two Node services lost 9% and 15% of their CPU time, under built-in
// functions such as Array.prototype.sort. A native frame keeps its address for symbolization.
func nameUnnamedFrames(dictionary pprofile.ProfilesDictionary) error {
	unknownFunction := int32(-1)
	// Entry 0 of every table is its zero value, which no stack names.
	for index, location := range dictionary.LocationTable().All() {
		if index == 0 || location.Lines().Len() > 0 || location.Address() != 0 || location.MappingIndex() != 0 {
			continue
		}
		if unknownFunction < 0 {
			var err error
			if unknownFunction, err = unknownFunctionIndex(dictionary); err != nil {
				return err
			}
		}
		location.Lines().AppendEmpty().SetFunctionIndex(unknownFunction)
	}
	return nil
}

func unknownFunctionIndex(dictionary pprofile.ProfilesDictionary) (int32, error) {
	name, err := pprofile.SetString(dictionary.StringTable(), unknownFrameName)
	if err != nil {
		return 0, err
	}
	function := pprofile.NewFunction()
	function.SetNameStrindex(name)
	return pprofile.SetFunction(dictionary.FunctionTable(), function)
}

func setIfMissing(attributes pcommon.Map, name, value string) {
	if value == "" {
		return
	}
	if current, exists := attributes.Get(name); !exists || current.AsString() == "" {
		attributes.PutStr(name, value)
	}
}

// sourceOfProcess reads the program through /proc, which also works for programs in containers. It
// finds nothing for a process that has just ended, so its last profile can miss the commit.
func (r *programReader) sourceOfProcess(pid int64) source {
	executable, err := os.Open("/proc/" + strconv.FormatInt(pid, 10) + "/exe")
	if err != nil {
		return source{}
	}
	defer func() { _ = executable.Close() }()
	id, ok := identifyProgram(executable)
	if !ok {
		return source{}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if known, ok := r.sources[id]; ok {
		return known
	}
	var program source
	// An error means that this is not a Go program.
	if info, err := buildinfo.Read(executable); err == nil {
		program = goBuildSource(info)
	}
	if len(r.sources) >= maxKnownPrograms {
		clear(r.sources)
	}
	r.sources[id] = program
	return program
}

func goBuildSource(info *debug.BuildInfo) source {
	program := source{repository: repositoryURL(info.Main.Path)}
	for _, setting := range info.Settings {
		switch {
		case setting.Key == "vcs.revision":
			program.commit = setting.Value
		case setting.Key == "vcs.modified" && setting.Value == "true":
			// The code had changes on top of the commit, so its lines can be different ones.
			return source{repository: program.repository}
		}
	}
	return program
}

// repositoryURL is empty unless the module path names the repository, which it does for these
// hosts: host, owner, repository. GitLab allows any number of groups, so the path is not enough.
func repositoryURL(modulePath string) string {
	parts := strings.Split(modulePath, "/")
	if len(parts) < 3 || (parts[0] != "github.com" && parts[0] != "bitbucket.org") {
		return ""
	}
	return "https://" + strings.Join(parts[:3], "/")
}
