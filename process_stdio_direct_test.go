package plugin

import (
	"errors"
	"reflect"
	"testing"
)

func TestDirectProcessStdioHandshakeIsExact(t *testing.T) {
	good := []string{"1", "1", "unix", "/owned", "grpc", "", "true", DirectProcessStdioCapability}
	for _, tc := range []struct {
		name     string
		parts    []string
		protocol Protocol
		want     bool
	}{
		{"matched", good, ProtocolGRPC, true},
		{"legacy", good[:7], ProtocolGRPC, false},
		{"missing", nil, ProtocolGRPC, false},
		{"wrong-protocol", good, Protocol("other"), false},
		{"extra", append(append([]string(nil), good...), "extra"), ProtocolGRPC, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateDirectProcessStdioHandshake(tc.protocol, tc.parts)
			if (err == nil) != tc.want || (err != nil && !errors.Is(err, ErrDirectProcessStdio)) {
				t.Fatalf("handshake result: %v", err)
			}
		})
	}
	bad := append([]string(nil), good...)
	bad[7] = "go-plugin/direct-process-stdio/latest"
	if !errors.Is(validateDirectProcessStdioHandshake(ProtocolGRPC, bad), ErrDirectProcessStdio) {
		t.Fatal("mismatched capability accepted")
	}
}

func TestDirectProcessStdioLaunchRequestDoesNotLeak(t *testing.T) {
	source := []string{"KEEP=literal", envDirectProcessStdio + "=stale", envDirectProcessStdio + "=other"}
	original := append([]string(nil), source...)
	if got := directProcessStdioEnvironment(source, false); !reflect.DeepEqual(got, []string{"KEEP=literal"}) {
		t.Fatal("inherited request survived legacy launch")
	}
	want := []string{"KEEP=literal", envDirectProcessStdio + "=" + DirectProcessStdioCapability}
	if got := directProcessStdioEnvironment(source, true); !reflect.DeepEqual(got, want) {
		t.Fatal("matched launch request was not exact")
	}
	if !reflect.DeepEqual(source, original) {
		t.Fatal("caller environment changed")
	}
}

func TestDirectProcessStdioEnvironmentPlatformKeys(t *testing.T) {
	source := []string{
		"KEEP=literal",
		envDirectProcessStdio + "=stale",
		"plugin_direct_process_stdio=lower",
		"Plugin_Direct_Process_Stdio=mixed",
		envDirectProcessStdio + "=duplicate",
		envDirectProcessStdio + "_EXTRA=keep",
		"PREFIX_" + envDirectProcessStdio + "=keep",
		"VALUE=" + envDirectProcessStdio,
		"=C:=C:\\owned",
		"NO_EQUALS",
	}
	original := append([]string(nil), source...)
	windows := []string{
		source[0], source[5], source[6], source[7], source[8], source[9],
	}
	unix := []string{
		source[0], source[2], source[3], source[5], source[6], source[7], source[8], source[9],
	}
	for _, platform := range []struct {
		goos string
		want []string
	}{
		{"windows", windows},
		{"linux", unix},
		{"darwin", unix},
	} {
		t.Run(platform.goos, func(t *testing.T) {
			for _, mode := range []struct {
				name     string
				required bool
			}{
				{"legacy", false},
				{"required", true},
			} {
				t.Run(mode.name, func(t *testing.T) {
					want := append([]string(nil), platform.want...)
					if mode.required {
						want = append(want, envDirectProcessStdio+"="+DirectProcessStdioCapability)
					}
					got := directProcessStdioEnvironmentForOS(source, mode.required, platform.goos)
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("environment: got %q, want %q", got, want)
					}
					if !reflect.DeepEqual(source, original) {
						t.Fatal("caller environment changed")
					}
					got[0] = "OWNED_RESULT=changed"
					if !reflect.DeepEqual(source, original) {
						t.Fatal("result aliases caller environment")
					}
				})
			}
		})
	}
}
