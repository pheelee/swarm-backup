package jobs

import (
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/swarm"
)

func TestBuildServiceSpecAppliesJobRestrictions(t *testing.T) {
	spec, err := BuildServiceSpec(validServiceConfig())
	if err != nil {
		t.Fatal(err)
	}
	if spec.Name != "sb-job-123" || spec.Labels[ComponentLabel] != jobComponent ||
		spec.Labels[JobLabel] != spec.Name {
		t.Fatalf("unexpected service identity: %+v", spec.Annotations)
	}
	if spec.Mode.Replicated == nil || spec.Mode.Replicated.Replicas == nil ||
		*spec.Mode.Replicated.Replicas != 1 {
		t.Fatalf("service is not single-replica: %+v", spec.Mode)
	}
	if spec.EndpointSpec == nil || spec.EndpointSpec.Mode != swarm.ResolutionModeDNSRR ||
		len(spec.EndpointSpec.Ports) != 0 {
		t.Fatalf("unexpected job endpoint: %+v", spec.EndpointSpec)
	}
	container := spec.TaskTemplate.ContainerSpec
	if container == nil {
		t.Fatal("service has no container spec")
	}
	if container.Image != "ghcr.io/example/swarm-backup:v1.2.3" ||
		len(container.Command) != 1 || container.Command[0] != "sb" ||
		strings.Join(container.Args, "|") != "restore|volume:db" {
		t.Fatalf("unexpected job command: %+v", container)
	}
	if !container.ReadOnly || len(container.CapabilityDrop) != 1 ||
		container.CapabilityDrop[0] != "ALL" || len(container.CapabilityAdd) != 0 {
		t.Fatalf("container restrictions missing: %+v", container)
	}
	if container.Labels[ComponentLabel] != jobComponent || container.Labels[JobLabel] != spec.Name {
		t.Fatalf("container ownership labels missing: %v", container.Labels)
	}
	if spec.TaskTemplate.RestartPolicy == nil ||
		spec.TaskTemplate.RestartPolicy.Condition != swarm.RestartPolicyConditionNone {
		t.Fatalf("restart policy is not disabled: %+v", spec.TaskTemplate.RestartPolicy)
	}
	if spec.TaskTemplate.Placement == nil ||
		strings.Join(spec.TaskTemplate.Placement.Constraints, "|") != "node.hostname==worker-a" {
		t.Fatalf("node pin missing: %+v", spec.TaskTemplate.Placement)
	}
	if len(spec.TaskTemplate.Networks) != 2 ||
		spec.TaskTemplate.Networks[0].Target != "control-network-id" ||
		spec.TaskTemplate.Networks[1].Target != "s3-network-id" {
		t.Fatalf("unexpected job networks: %+v", spec.TaskTemplate.Networks)
	}
	if len(container.Secrets) != 3 ||
		container.Secrets[0].File.Name != "/run/secrets/sb_repo_password" ||
		container.Secrets[0].File.Mode != 0o400 {
		t.Fatalf("unexpected job secrets: %+v", container.Secrets)
	}
	if len(container.Mounts) != 3 || container.Mounts[0].Type != mount.TypeTmpfs ||
		container.Mounts[0].Target != "/tmp" ||
		container.Mounts[1].Type != mount.TypeVolume ||
		container.Mounts[1].Target != "/cache" ||
		container.Mounts[2].Source != "/var/run/docker.sock" ||
		container.Mounts[2].Target != "/var/run/docker.sock" {
		t.Fatalf("unexpected job mounts: %+v", container.Mounts)
	}
	if strings.Join(container.Env, "|") !=
		"SB_REPOSITORY=s3:https://s3.example/repo|SB_LOCK_WAIT=30m0s|XDG_CACHE_HOME=/cache|SB_S3_REGION=us-east-1|SB_S3_BUCKET_LOOKUP=path" {
		t.Fatalf("unexpected allow-listed environment: %v", container.Env)
	}
}

func TestBuildServiceSpecPassesManagerURLAndQuiesceSecret(t *testing.T) {
	config := validServiceConfig()
	config.ManagerURL = "http://sb-manager:8080"
	config.Secrets = append(config.Secrets, Secret{ID: "manager-token-id", Name: "sb_manager_token"})
	spec, err := BuildServiceSpec(config)
	if err != nil {
		t.Fatal(err)
	}
	container := spec.TaskTemplate.ContainerSpec
	if !containsEnv(container.Env, "SB_MANAGER_URL=http://sb-manager:8080") {
		t.Fatalf("manager URL was not passed to job: %v", container.Env)
	}
	found := false
	for _, secret := range container.Secrets {
		if secret.SecretName == "sb_manager_token" &&
			secret.File != nil && secret.File.Name == "/run/secrets/sb_manager_token" {
			found = true
		}
	}
	if !found {
		t.Fatalf("manager token secret was not mounted: %+v", container.Secrets)
	}
}

func TestBuildServiceSpecValidatesUnsafeAndIncompleteConfiguration(t *testing.T) {
	tests := []struct {
		name   string
		change func(*ServiceConfig)
	}{
		{name: "missing service name", change: func(c *ServiceConfig) { c.Name = "" }},
		{name: "invalid service name", change: func(c *ServiceConfig) { c.Name = "job && evil" }},
		{name: "unpinned latest image", change: func(c *ServiceConfig) { c.Image = "ghcr.io/example/swarm-backup:latest" }},
		{name: "missing image tag", change: func(c *ServiceConfig) { c.Image = "ghcr.io/example/swarm-backup" }},
		{name: "missing args", change: func(c *ServiceConfig) { c.Args = nil }},
		{name: "repository newline", change: func(c *ServiceConfig) { c.Repository = "repo\n--option" }},
		{name: "constraint injection", change: func(c *ServiceConfig) { c.Node = "worker-a && node.role==manager" }},
		{name: "invalid lookup", change: func(c *ServiceConfig) { c.S3BucketLookup = "other" }},
		{name: "invalid manager URL", change: func(c *ServiceConfig) { c.ManagerURL = "http://manager/api?token=bad" }},
		{name: "invalid lock wait", change: func(c *ServiceConfig) { c.LockWait = 0 }},
		{name: "secret traversal", change: func(c *ServiceConfig) { c.Secrets[0].Name = "../password" }},
		{name: "duplicate secret targets", change: func(c *ServiceConfig) { c.Secrets[1].Name = c.Secrets[0].Name }},
		{name: "duplicate networks", change: func(c *ServiceConfig) { c.Networks[1] = c.Networks[0] }},
		{name: "restore labels without a volume", change: func(c *ServiceConfig) { c.RestoreLabels = map[string]string{"backup.enable": "true"} }},
		{name: "unsupported restore label", change: func(c *ServiceConfig) {
			c.RestoreVolume = "db"
			c.RestoreLabels = map[string]string{"backup.unknown": "value"}
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := validServiceConfig()
			test.change(&config)
			if _, err := BuildServiceSpec(config); err == nil {
				t.Fatal("BuildServiceSpec accepted invalid configuration")
			}
		})
	}
}

func containsEnv(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func TestBuildServiceSpecDoesNotMutateInputSlices(t *testing.T) {
	config := validServiceConfig()
	args := append([]string(nil), config.Args...)
	networks := append([]string(nil), config.Networks...)
	secrets := append([]Secret(nil), config.Secrets...)
	if _, err := BuildServiceSpec(config); err != nil {
		t.Fatal(err)
	}
	if strings.Join(config.Args, "|") != strings.Join(args, "|") ||
		strings.Join(config.Networks, "|") != strings.Join(networks, "|") ||
		len(config.Secrets) != len(secrets) {
		t.Fatal("BuildServiceSpec mutated its input")
	}
}

func TestBuildServiceSpecMountsBackupSourceReadOnly(t *testing.T) {
	config := validServiceConfig()
	config.TaskName = "backup"
	config.Args = []string{"_job", "backup", "now"}
	config.SourceVolumeRoot = "/var/lib/docker/volumes"
	spec, err := BuildServiceSpec(config)
	if err != nil {
		t.Fatal(err)
	}
	mounts := spec.TaskTemplate.ContainerSpec.Mounts
	if len(mounts) != 5 || mounts[3].Type != mount.TypeBind ||
		mounts[3].Source != config.SourceVolumeRoot ||
		mounts[3].Target != "/source/volumes" || !mounts[3].ReadOnly ||
		mounts[4].Type != mount.TypeBind || mounts[4].Source != "/proc/1/mountinfo" ||
		mounts[4].Target != "/run/swarm-backup-host-mountinfo" || !mounts[4].ReadOnly {
		t.Fatalf("backup source is not mounted read-only: %+v", mounts)
	}
	if !sameStrings(spec.TaskTemplate.ContainerSpec.CapabilityAdd, []string{"DAC_READ_SEARCH"}) {
		t.Fatalf("backup read capability missing: %+v", spec.TaskTemplate.ContainerSpec.CapabilityAdd)
	}
	if !recognizedJob(swarm.Service{Spec: spec}) {
		t.Fatal("backup job is not recognized for guarded cleanup")
	}
	config.MountDockerSock = false
	if _, err := BuildServiceSpec(config); err == nil {
		t.Fatal("backup job without a node-local Docker socket was accepted")
	}
}

func TestBuildServiceSpecMountsRestoreVolumeWithSnapshotLabels(t *testing.T) {
	config := validServiceConfig()
	config.RestoreVolume = "db-copy"
	config.RestoreLabels = map[string]string{
		"backup.enable":    "true",
		"backup.retention": "7/4",
	}
	spec, err := BuildServiceSpec(config)
	if err != nil {
		t.Fatal(err)
	}
	mounts := spec.TaskTemplate.ContainerSpec.Mounts
	if len(mounts) != 4 {
		t.Fatalf("restore mount missing: %+v", mounts)
	}
	restore := mounts[3]
	if restore.Type != mount.TypeVolume || restore.Source != "db-copy" ||
		restore.Target != "/restore" || restore.VolumeOptions == nil ||
		!restore.VolumeOptions.NoCopy || restore.VolumeOptions.DriverConfig == nil ||
		restore.VolumeOptions.DriverConfig.Name != "local" ||
		restore.VolumeOptions.Labels["backup.enable"] != "true" {
		t.Fatalf("restore mount does not preserve snapshot labels: %+v", restore)
	}
	if strings.Join(spec.TaskTemplate.ContainerSpec.CapabilityAdd, "|") !=
		strings.Join(restoreCapabilities, "|") {
		t.Fatalf("restore job lacks the restricted filesystem capabilities: %v",
			spec.TaskTemplate.ContainerSpec.CapabilityAdd)
	}
	config.RestoreLabels["backup.enable"] = "false"
	if restore.VolumeOptions.Labels["backup.enable"] != "true" {
		t.Fatal("restore mount retained mutable input labels")
	}
}

func TestBuildServiceSpecRestrictsWritableSourceRootToRelabel(t *testing.T) {
	config := validServiceConfig()
	config.TaskName = "relabel"
	config.Args = []string{"_job", "relabel", "db", "--set", "backup.enable=true"}
	config.SourceVolumeRoot = "/var/lib/docker/volumes"
	config.WritableSourceVolumeRoot = true
	spec, err := BuildServiceSpec(config)
	if err != nil {
		t.Fatal(err)
	}
	container := spec.TaskTemplate.ContainerSpec
	var sourceMount *mount.Mount
	for index := range container.Mounts {
		if container.Mounts[index].Target == "/source/volumes" {
			sourceMount = &container.Mounts[index]
			break
		}
	}
	if sourceMount == nil || sourceMount.ReadOnly {
		t.Fatalf("relabel volumes root was not mounted read-write: %+v", container.Mounts)
	}
	if strings.Join(container.CapabilityAdd, "|") != strings.Join(restoreCapabilities, "|") {
		t.Fatalf("relabel job lacks restricted restore capabilities: %v", container.CapabilityAdd)
	}
	if !recognizedJob(swarm.Service{Spec: spec}) {
		t.Fatal("relabel job is not recognized for guarded cleanup")
	}
	config.TaskName = "backup"
	if _, err := BuildServiceSpec(config); err == nil {
		t.Fatal("non-relabel job was allowed a writable source volume root")
	}
}

func TestBuildServiceSpecAllowsSecretlessRestorePreflight(t *testing.T) {
	config := validServiceConfig()
	config.TaskName = "restore-preflight"
	config.Secrets = nil
	config.Args = []string{"_job", "restore-preflight", "db"}
	config.SourceVolumeRoot = "/var/lib/docker/volumes"
	spec, err := BuildServiceSpec(config)
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.TaskTemplate.ContainerSpec.Secrets) != 0 {
		t.Fatalf("preflight job unexpectedly mounts secrets: %+v", spec.TaskTemplate.ContainerSpec.Secrets)
	}
	config.TaskName = "restore"
	if _, err := BuildServiceSpec(config); err == nil {
		t.Fatal("secretless restore job was accepted")
	}
}

func validServiceConfig() ServiceConfig {
	return ServiceConfig{
		Name:            "sb-job-123",
		Image:           "ghcr.io/example/swarm-backup:v1.2.3",
		Args:            []string{"restore", "volume:db"},
		Node:            "worker-a",
		Networks:        []string{"control-network-id", "s3-network-id"},
		Secrets:         []Secret{{ID: "password-id", Name: "sb_repo_password"}, {ID: "access-id", Name: "sb_s3_access_key"}, {ID: "secret-id", Name: "sb_s3_secret_key"}},
		Repository:      "s3:https://s3.example/repo",
		S3Region:        "us-east-1",
		S3BucketLookup:  "path",
		LockWait:        30 * time.Minute,
		MountDockerSock: true,
	}
}
