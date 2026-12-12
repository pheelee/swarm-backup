package jobs

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/distribution/reference"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/swarm"
	appconfig "github.com/pheelee/swarm-backup/internal/config"
)

const (
	ComponentLabel = "swarm-backup.component"
	JobLabel       = "swarm-backup.job"
	jobComponent   = "job"
	tmpfsSize      = 64 * 1024 * 1024
)

var restoreCapabilities = []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "MKNOD", "SETFCAP"}

type Secret struct {
	ID   string
	Name string
}

type ServiceConfig struct {
	Name                     string
	Image                    string
	Args                     []string
	TaskName                 string
	Node                     string
	Networks                 []string
	Secrets                  []Secret
	Repository               string
	ManagerURL               string
	S3Region                 string
	S3BucketLookup           string
	LockWait                 time.Duration
	MountDockerSock          bool
	SourceVolumeRoot         string
	WritableSourceVolumeRoot bool
	RestoreVolume            string
	RestoreLabels            map[string]string
}

func BuildServiceSpec(config ServiceConfig) (swarm.ServiceSpec, error) {
	if !validServiceName(config.Name) {
		return swarm.ServiceSpec{}, errors.New("job service name is invalid")
	}
	if err := validatePinnedImage(config.Image); err != nil {
		return swarm.ServiceSpec{}, err
	}
	if len(config.Args) == 0 || strings.TrimSpace(config.Args[0]) == "" {
		return swarm.ServiceSpec{}, errors.New("job command arguments are required")
	}
	if strings.ContainsAny(config.TaskName, "\r\n") {
		return swarm.ServiceSpec{}, errors.New("job task name must be a single line")
	}
	if strings.TrimSpace(config.Repository) == "" || strings.ContainsAny(config.Repository, "\r\n") {
		return swarm.ServiceSpec{}, errors.New("job repository is required and must be a single line")
	}
	if config.Node != "" && strings.ContainsAny(config.Node, "\r\n\t ,=&|()") {
		return swarm.ServiceSpec{}, errors.New("job node constraint is invalid")
	}
	if strings.ContainsAny(config.S3Region, "\r\n") {
		return swarm.ServiceSpec{}, errors.New("S3 region must be a single line")
	}
	if config.ManagerURL != "" {
		if err := appconfig.ValidateManagerURL(config.ManagerURL); err != nil {
			return swarm.ServiceSpec{}, fmt.Errorf("job manager URL: %w", err)
		}
	}
	if config.S3BucketLookup != "" && config.S3BucketLookup != "auto" &&
		config.S3BucketLookup != "path" && config.S3BucketLookup != "dns" {
		return swarm.ServiceSpec{}, errors.New("S3 bucket lookup must be auto, path, or dns")
	}
	if config.LockWait <= 0 {
		return swarm.ServiceSpec{}, errors.New("job lock wait must be positive")
	}
	if config.SourceVolumeRoot != "" && !filepath.IsAbs(config.SourceVolumeRoot) {
		return swarm.ServiceSpec{}, errors.New("job source volume root must be absolute")
	}
	if config.TaskName == "backup" && (len(config.Args) < 3 || config.Args[0] != "_job" ||
		config.Args[1] != "backup" || config.Args[2] != "now" || !config.MountDockerSock ||
		config.SourceVolumeRoot == "" || config.RestoreVolume != "") {
		return swarm.ServiceSpec{}, errors.New("backup jobs require the read-only source volume root and Docker socket")
	}
	if config.TaskName == "relabel" && !config.WritableSourceVolumeRoot {
		return swarm.ServiceSpec{}, errors.New("relabel jobs require the writable source volume root")
	}
	if config.WritableSourceVolumeRoot &&
		(config.TaskName != "relabel" || len(config.Args) < 5 ||
			config.Args[0] != "_job" || config.Args[1] != "relabel" ||
			!config.MountDockerSock || config.SourceVolumeRoot == "" ||
			config.RestoreVolume != "" || len(config.RestoreLabels) > 0) {
		return swarm.ServiceSpec{}, errors.New("writable source volume root is restricted to relabel jobs")
	}
	var secrets []*swarm.SecretReference
	if len(config.Secrets) == 0 {
		if !secretlessRestorePreflight(config) {
			return swarm.ServiceSpec{}, errors.New("job secrets are required")
		}
	} else {
		builtSecrets, err := buildSecretReferences(config.Secrets)
		if err != nil {
			return swarm.ServiceSpec{}, err
		}
		secrets = builtSecrets
	}
	networks, err := buildNetworks(config.Networks)
	if err != nil {
		return swarm.ServiceSpec{}, err
	}

	labels := map[string]string{
		ComponentLabel: jobComponent,
		JobLabel:       config.Name,
	}
	restart := swarm.RestartPolicyConditionNone
	replicas := uint64(1)
	constraints := []string(nil)
	if config.Node != "" {
		constraints = []string{"node.hostname==" + config.Node}
	}
	env := []string{
		"SB_REPOSITORY=" + config.Repository,
		"SB_LOCK_WAIT=" + config.LockWait.String(),
		"XDG_CACHE_HOME=/cache",
	}
	if config.S3Region != "" {
		env = append(env, "SB_S3_REGION="+config.S3Region)
	}
	if config.ManagerURL != "" {
		env = append(env, "SB_MANAGER_URL="+config.ManagerURL)
	}
	if config.S3BucketLookup != "" {
		env = append(env, "SB_S3_BUCKET_LOOKUP="+config.S3BucketLookup)
	}
	mounts := []mount.Mount{
		{
			Type:   mount.TypeTmpfs,
			Target: "/tmp",
			TmpfsOptions: &mount.TmpfsOptions{
				SizeBytes: tmpfsSize,
				Mode:      0o1777,
			},
		},
		{
			Type:   mount.TypeVolume,
			Target: "/cache",
			VolumeOptions: &mount.VolumeOptions{
				NoCopy: true,
			},
		},
	}
	if config.MountDockerSock {
		mounts = append(mounts, mount.Mount{
			Type:   mount.TypeBind,
			Source: "/var/run/docker.sock",
			Target: "/var/run/docker.sock",
		})
	}
	if config.SourceVolumeRoot != "" {
		mounts = append(mounts, mount.Mount{
			Type:     mount.TypeBind,
			Source:   filepath.Clean(config.SourceVolumeRoot),
			Target:   "/source/volumes",
			ReadOnly: !config.WritableSourceVolumeRoot,
		}, mount.Mount{
			Type:     mount.TypeBind,
			Source:   "/proc/1/mountinfo",
			Target:   "/run/swarm-backup-host-mountinfo",
			ReadOnly: true,
		})
	}
	if config.RestoreVolume != "" {
		if !validVolumeName(config.RestoreVolume) {
			return swarm.ServiceSpec{}, errors.New("job restore volume name is invalid")
		}
		if err := validateRestoreLabels(config.RestoreLabels); err != nil {
			return swarm.ServiceSpec{}, err
		}
		mounts = append(mounts, mount.Mount{
			Type:   mount.TypeVolume,
			Source: config.RestoreVolume,
			Target: "/restore",
			VolumeOptions: &mount.VolumeOptions{
				NoCopy: true,
				Labels: cloneLabels(config.RestoreLabels),
				DriverConfig: &mount.Driver{
					Name: "local",
				},
			},
		})
	} else if len(config.RestoreLabels) > 0 {
		return swarm.ServiceSpec{}, errors.New("job restore labels require a restore volume")
	}
	capabilityAdd := []string(nil)
	if config.TaskName == "backup" {
		capabilityAdd = []string{"DAC_READ_SEARCH"}
	}
	if config.RestoreVolume != "" {
		capabilityAdd = append([]string(nil), restoreCapabilities...)
	}
	if config.WritableSourceVolumeRoot {
		capabilityAdd = append([]string(nil), restoreCapabilities...)
	}
	return swarm.ServiceSpec{
		Annotations: swarm.Annotations{
			Name:   config.Name,
			Labels: cloneLabels(labels),
		},
		Mode: swarm.ServiceMode{
			Replicated: &swarm.ReplicatedService{Replicas: &replicas},
		},
		EndpointSpec: &swarm.EndpointSpec{Mode: swarm.ResolutionModeDNSRR},
		TaskTemplate: swarm.TaskSpec{
			ContainerSpec: &swarm.ContainerSpec{
				Image:          config.Image,
				Labels:         cloneLabels(labels),
				Command:        []string{"sb"},
				Args:           append([]string(nil), config.Args...),
				Env:            env,
				ReadOnly:       true,
				CapabilityDrop: []string{"ALL"},
				CapabilityAdd:  capabilityAdd,
				Mounts:         mounts,
				Secrets:        secrets,
			},
			RestartPolicy: &swarm.RestartPolicy{Condition: restart},
			Placement:     &swarm.Placement{Constraints: constraints},
			Networks:      networks,
		},
	}, nil
}

func secretlessRestorePreflight(config ServiceConfig) bool {
	return config.TaskName == "restore-preflight" &&
		len(config.Args) == 3 && config.Args[0] == "_job" &&
		config.Args[1] == "restore-preflight" && config.Args[2] != "" &&
		config.MountDockerSock && config.SourceVolumeRoot != "" &&
		config.RestoreVolume == "" && len(config.RestoreLabels) == 0
}

func validatePinnedImage(image string) error {
	if strings.TrimSpace(image) != image || image == "" {
		return errors.New("job image must be pinned")
	}
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return fmt.Errorf("job image must be a valid pinned image: %w", err)
	}
	if _, digested := named.(reference.Digested); digested {
		return nil
	}
	tagged, ok := named.(reference.Tagged)
	if !ok {
		return errors.New("job image must include a tag or digest")
	}
	if tagged.Tag() == "latest" {
		return errors.New("job image must not use the latest tag")
	}
	return nil
}

func validServiceName(value string) bool {
	if value == "" || len(value) > 63 {
		return false
	}
	for i := range len(value) {
		char := value[i]
		alphaNumeric := char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' ||
			char >= '0' && char <= '9'
		if alphaNumeric {
			continue
		}
		if i > 0 && (char == '.' || char == '_' || char == '-') {
			continue
		}
		return false
	}
	return true
}

func validVolumeName(value string) bool {
	if value == "" || len(value) > 255 {
		return false
	}
	for i := range len(value) {
		char := value[i]
		alphaNumeric := char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' ||
			char >= '0' && char <= '9'
		if alphaNumeric {
			continue
		}
		if i > 0 && (char == '.' || char == '_' || char == '-') {
			continue
		}
		return false
	}
	return true
}

func validateRestoreLabels(labels map[string]string) error {
	for key := range labels {
		if !strings.HasPrefix(key, "backup.") {
			return fmt.Errorf("job restore label %q is outside the backup namespace", key)
		}
	}
	if _, err := appconfig.ParseVolumeLabels(labels, appconfig.Retention{}); err != nil {
		return fmt.Errorf("job restore labels are invalid: %w", err)
	}
	return nil
}

func buildSecretReferences(values []Secret) ([]*swarm.SecretReference, error) {
	if len(values) == 0 {
		return nil, errors.New("job secrets are required")
	}
	seenTargets := make(map[string]struct{}, len(values))
	result := make([]*swarm.SecretReference, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value.ID) == "" || strings.ContainsAny(value.ID, "\r\n\t ") ||
			strings.TrimSpace(value.Name) == "" ||
			strings.ContainsAny(value.Name, "/\\\r\n") || value.Name == "." || value.Name == ".." {
			return nil, errors.New("job secret IDs and single-component names are required")
		}
		if _, exists := seenTargets[value.Name]; exists {
			return nil, fmt.Errorf("duplicate job secret target %q", value.Name)
		}
		seenTargets[value.Name] = struct{}{}
		result = append(result, &swarm.SecretReference{
			SecretID:   value.ID,
			SecretName: value.Name,
			File: &swarm.SecretReferenceFileTarget{
				Name: path.Join("/run/secrets", value.Name),
				UID:  "0",
				GID:  "0",
				Mode: 0o400,
			},
		})
	}
	return result, nil
}

func buildNetworks(values []string) ([]swarm.NetworkAttachmentConfig, error) {
	seen := make(map[string]struct{}, len(values))
	result := make([]swarm.NetworkAttachmentConfig, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) == "" || strings.ContainsAny(value, "\r\n\t ") {
			return nil, errors.New("job network IDs must be non-empty single-line values")
		}
		if _, exists := seen[value]; exists {
			return nil, fmt.Errorf("duplicate job network ID %q", value)
		}
		seen[value] = struct{}{}
		result = append(result, swarm.NetworkAttachmentConfig{Target: value})
	}
	return result, nil
}

func cloneLabels(values map[string]string) map[string]string {
	result := make(map[string]string, len(values))
	for key, value := range values {
		result[key] = value
	}
	return result
}
