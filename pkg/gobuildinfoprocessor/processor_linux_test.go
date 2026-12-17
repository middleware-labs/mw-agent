package gobuildinfoprocessor

import (
	"context"
	"os"
	"os/exec"
	"runtime/debug"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pprofile"
	"go.opentelemetry.io/collector/processor/processortest"
	"go.opentelemetry.io/collector/processor/xprocessor"
)

func buildInfo(path string, settings ...string) *debug.BuildInfo {
	info := &debug.BuildInfo{Main: debug.Module{Path: path}}
	for i := 0; i < len(settings); i += 2 {
		info.Settings = append(info.Settings, debug.BuildSetting{Key: settings[i], Value: settings[i+1]})
	}
	return info
}

func TestGoBuildSource(t *testing.T) {
	tests := []struct {
		name string
		info *debug.BuildInfo
		want source
	}{
		{
			name: "clean build",
			info: buildInfo("github.com/acme/orders", "vcs.revision", "abc1234", "vcs.modified", "false"),
			want: source{commit: "abc1234", repository: "https://github.com/acme/orders"},
		},
		{
			name: "the code differs from the commit",
			info: buildInfo("github.com/acme/orders", "vcs.revision", "abc1234", "vcs.modified", "true"),
			want: source{repository: "https://github.com/acme/orders"},
		},
		{
			name: "module in a folder of the repository",
			info: buildInfo("github.com/acme/shop/services/orders/v2", "vcs.revision", "abc1234"),
			want: source{commit: "abc1234", repository: "https://github.com/acme/shop"},
		},
		{
			name: "a path that does not name a repository",
			info: buildInfo("example.com/orders", "vcs.revision", "abc1234"),
			want: source{commit: "abc1234"},
		},
		{name: "built without git", info: buildInfo("orders")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, goBuildSource(tt.info))
		})
	}
}

// consume sends the profiles through the processor.
func consume(t *testing.T, profiles pprofile.Profiles) pprofile.Profiles {
	t.Helper()
	factory, ok := NewFactory().(xprocessor.Factory)
	require.True(t, ok)
	sink := &consumertest.ProfilesSink{}
	processor, err := factory.CreateProfiles(context.Background(), processortest.NewNopSettings(factory.Type()), factory.CreateDefaultConfig(), sink)
	require.NoError(t, err)

	require.NoError(t, processor.ConsumeProfiles(context.Background(), profiles))

	require.Len(t, sink.AllProfiles(), 1)
	return sink.AllProfiles()[0]
}

// process sends the resource attributes through the processor.
func process(t *testing.T, attributes map[string]any) map[string]any {
	t.Helper()
	profiles := pprofile.NewProfiles()
	require.NoError(t, profiles.ResourceProfiles().AppendEmpty().Resource().Attributes().FromRaw(attributes))

	return consume(t, profiles).ResourceProfiles().At(0).Resource().Attributes().AsRaw()
}

// This test is itself a Go program, built from this module.
func TestProcessorReadsARunningGoProgram(t *testing.T) {
	got := process(t, map[string]any{"process.pid": os.Getpid()})

	assert.Equal(t, "https://github.com/middleware-labs/mw-agent", got["service_repository"])
}

// The transform processor leaves an empty attribute behind when it copies one that does not exist.
func TestProcessorReplacesEmptyValues(t *testing.T) {
	got := process(t, map[string]any{"process.pid": os.Getpid(), "service_repository": nil})

	assert.Equal(t, "https://github.com/middleware-labs/mw-agent", got["service_repository"])
}

func TestProcessorKeepsValuesThatAreSet(t *testing.T) {
	attributes := map[string]any{
		"process.pid":        int64(os.Getpid()),
		"service_repository": "https://github.com/acme/fork",
		"service_git_ref":    "abc1234",
	}

	assert.Equal(t, attributes, process(t, attributes))
}

func TestProcessorLeavesOtherProfilesAlone(t *testing.T) {
	sleep := exec.Command("sleep", "60")
	require.NoError(t, sleep.Start())
	t.Cleanup(func() { _ = sleep.Process.Kill(); _ = sleep.Wait() })
	ended := exec.Command("true")
	require.NoError(t, ended.Run())

	for name, attributes := range map[string]map[string]any{
		"not a Go program":  {"process.pid": int64(sleep.Process.Pid)},
		"process has ended": {"process.pid": int64(ended.Process.Pid)},
		"no process":        {"service.name": "orders"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, attributes, process(t, attributes))
		})
	}
}

// Pyroscope keeps one of several profiles that have the same labels and time, and the process number
// is no label there. Without different times, a program with many processes loses most of its CPU.
func TestProcessorGivesEveryProcessItsOwnTime(t *testing.T) {
	const reportTime = pcommon.Timestamp(1_797_448_604_123_456_789)
	report := func(processes ...map[string]any) []pcommon.Timestamp {
		profiles := pprofile.NewProfiles()
		for _, attributes := range processes {
			resourceProfiles := profiles.ResourceProfiles().AppendEmpty()
			require.NoError(t, resourceProfiles.Resource().Attributes().FromRaw(attributes))
			resourceProfiles.ScopeProfiles().AppendEmpty().Profiles().AppendEmpty().SetTime(reportTime)
		}
		var times []pcommon.Timestamp
		for _, resourceProfiles := range consume(t, profiles).ResourceProfiles().All() {
			times = append(times, resourceProfiles.ScopeProfiles().At(0).Profiles().At(0).Time())
		}
		return times
	}
	worker1 := map[string]any{"service.name": "postgres", "process.pid": int64(4_194_301)}
	worker2 := map[string]any{"service.name": "postgres", "process.pid": int64(4_194_302)}

	times := report(worker1, worker2, map[string]any{"service.name": "no process"})

	assert.NotEqual(t, times[0], times[1])
	assert.InDelta(t, uint64(reportTime), uint64(times[1]), float64(5*time.Millisecond), "the profile stays where it was on a chart")
	assert.Equal(t, reportTime, times[2])
	// The order of the processes changes from report to report.
	assert.Equal(t, []pcommon.Timestamp{times[1], times[0]}, report(worker2, worker1))
}

// The profiler leaves a JavaScript frame it cannot name without name, address and file, and
// Pyroscope drops every sample that has such a frame: Node lost the time of its built-in functions.
func TestProcessorNamesFramesWithoutName(t *testing.T) {
	profiles := pprofile.NewProfiles()
	dictionary := profiles.Dictionary()
	dictionary.StringTable().FromRaw([]string{"", "updateInventory", "profile.frame.type", "v8js"})
	dictionary.FunctionTable().AppendEmpty()
	dictionary.FunctionTable().AppendEmpty().SetNameStrindex(1)
	dictionary.MappingTable().AppendEmpty()
	frameType := dictionary.AttributeTable().AppendEmpty()
	frameType.SetKeyStrindex(2)
	frameType.Value().SetStr("v8js")
	locations := dictionary.LocationTable()
	locations.AppendEmpty()
	locations.AppendEmpty().Lines().AppendEmpty().SetFunctionIndex(1)
	locations.AppendEmpty().AttributeIndices().Append(0)
	locations.AppendEmpty().SetAddress(0x4010)

	dictionary = consume(t, profiles).Dictionary()

	locations = dictionary.LocationTable()
	name := func(location pprofile.Location) string {
		require.Equal(t, 1, location.Lines().Len())
		function := dictionary.FunctionTable().At(int(location.Lines().At(0).FunctionIndex()))
		return dictionary.StringTable().At(int(function.NameStrindex()))
	}
	assert.Equal(t, 0, locations.At(0).Lines().Len(), "entry 0 of a table is its zero value")
	assert.Equal(t, "updateInventory", name(locations.At(1)))
	assert.Equal(t, "[unknown]", name(locations.At(2)))
	assert.Equal(t, []int32{0}, locations.At(2).AttributeIndices().AsRaw(), "the frame type stays")
	assert.Equal(t, 0, locations.At(3).Lines().Len(), "a native frame keeps its address for symbolization")
}
