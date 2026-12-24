package runner

import (
	"slices"
	"strings"
	"testing"
)

func testService(t *testing.T) ServiceSpec {
	t.Helper()
	s := parseEnv(t, "version: 1\nservices:\n  - name: postgres\n    image: "+pgImage+"\n    env: {POSTGRES_PASSWORD: postgres}\n"+
		"    command: [postgres, -c, fsync=off]\n    memoryMB: 1024\n").Services[0]
	return ServiceSpec{RunID: startRun, Generation: 3, Service: s, Network: []string{"--network", "ir-x", "--dns", "192.0.2.1"}, CPUs: 2}
}

// A service gets the run network, its caps on memory, CPU and processes, its name, and nothing of
// the host's or the run's: no mount, port, socket, device, token or added host. Of capabilities it
// has exactly the three the official Postgres entrypoint needs to change user.
func TestDockerServiceArgs(t *testing.T) {
	t.Parallel()
	args := DockerServiceArgs(testService(t))
	line := strings.Join(args, " ")
	img := slices.Index(args, pgImage)
	if img < 0 || !slices.Equal(args[img+1:], []string{"postgres", "-c", "fsync=off"}) {
		t.Fatalf("the image and its command: %s", line)
	}
	opts := args[:img]
	for _, want := range []string{"--name ir-0123abcd0000-g3-postgres", "--cap-drop ALL", "--security-opt no-new-privileges", "--restart no",
		"--pull never", "--memory 1024m", "--memory-swap 1024m", "--cpus 2", "--pids-limit 2048", "--network ir-x", "--network-alias postgres",
		"--label intelligence.run=" + startRun, "--label intelligence.generation=3", "--label intelligence.service=postgres",
		"-e POSTGRES_PASSWORD=postgres"} {
		if !strings.Contains(line, want) {
			t.Errorf("lacks %q: %s", want, line)
		}
	}
	var caps, env []string
	for i, a := range opts {
		switch a {
		case "--cap-add":
			caps = append(caps, opts[i+1])
		case "-e":
			env = append(env, opts[i+1])
		}
		for _, bad := range []string{"-v", "--volume", "--mount", "--volumes-from", "-p", "--publish", "-P", "--publish-all", "--privileged", "--device",
			"--add-host", "--env-file", "--gpus", "--pid", "--ipc", "--userns", "--user", "--group-add", "--link"} {
			if a == bad || strings.HasPrefix(a, bad+"=") {
				t.Errorf("has %s: %s", a, line)
			}
		}
	}
	if !slices.Equal(caps, []string{"CHOWN", "SETGID", "SETUID"}) {
		t.Errorf("capabilities %v, want only the three that Postgres needs", caps)
	}
	if !slices.Equal(env, []string{"POSTGRES_PASSWORD=postgres"}) {
		t.Errorf("environment %v, want only the file's", env)
	}
	if strings.Contains(line, "docker.sock") || strings.Contains(line, IODir) || strings.Contains(line, "igt_") {
		t.Errorf("a socket or token: %s", line)
	}
}

// A run given no CPU limit still caps its services.
func TestDockerServiceArgsAlwaysCapsCPUs(t *testing.T) {
	t.Parallel()
	s := testService(t)
	s.CPUs = 0
	if line := strings.Join(DockerServiceArgs(s), " "); !strings.Contains(line, "--cpus 2") {
		t.Fatalf("no CPU cap: %s", line)
	}
}
