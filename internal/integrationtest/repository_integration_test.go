//go:build integration

package integrationtest

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/pheelee/swarm-backup/internal/config"
	"github.com/pheelee/swarm-backup/internal/snapshot"
)

func TestRepositoryCommands(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
	defer cancel()
	h := integrationHarness
	accessKey, secretKey := h.MinIOCredentials()
	repository := "s3:" + h.MinIOEndpoint() + "/sbtest-repository/repo"
	if output, err := h.outer(ctx, "run", "--rm",
		"--label", testLabel+"=true", "--label", runLabel+"="+h.runID,
		"--network", h.network, curlImage,
		"--fail", "--silent", "--show-error",
		"--aws-sigv4", "aws:amz:us-east-1:s3",
		"--user", accessKey+":"+secretKey,
		"-X", "PUT", "http://minio:9000/sbtest-repository"); err != nil {
		t.Fatalf("create test bucket: %v: %s", err, output)
	}
	directEnv := map[string]string{
		"SB_REPOSITORY":       repository,
		"SB_S3_BUCKET_LOOKUP": "path",
		"SB_REPO_PASSWORD":    "disposable-repository-password",
		"SB_S3_ACCESS_KEY":    accessKey,
		"SB_S3_SECRET_KEY":    secretKey,
	}
	runDirect := func(args ...string) string {
		t.Helper()
		output, err := h.RunSB(ctx, h.Manager(), "", testRuntimeImage, directEnv, append([]string{"--direct"}, args...)...)
		if err != nil {
			t.Fatalf("direct %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	if got := runDirect("init"); got != "Repository initialized." {
		t.Fatalf("first direct init = %q", got)
	}
	if got := runDirect("init"); got != "Repository already initialized." {
		t.Fatalf("second direct init = %q", got)
	}

	for _, command := range []string{
		"printf disposable-repository-password | docker secret create sb_repo_password -",
		"printf sb-integration-access-id | docker secret create sb_s3_access_key -",
		"printf sbtest-password-for-disposable-tests | docker secret create sb_s3_secret_key -",
		"printf generic+http://" + h.runID + "-alerts:8081/alerts | docker secret create sb_shoutrrr_url -",
		"printf integration-token | docker secret create sb_manager_token -",
	} {
		if output, err := h.execNode(ctx, h.Manager(), "sh", "-c", command); err != nil {
			t.Fatalf("create integration secret: %v: %s", err, output)
		}
	}
	if output, err := h.execNode(ctx, h.Manager(),
		"docker", "network", "create", "--driver", "overlay", "sb-control"); err != nil {
		t.Fatalf("create integration control network: %v: %s", err, output)
	}
	swarmEnv := map[string]string{
		"DOCKER_HOST":         "unix:///var/run/docker.sock",
		"SB_REPOSITORY":       repository,
		"SB_S3_BUCKET_LOOKUP": "path",
		"SB_JOB_IMAGE":        testRuntimeImage,
	}
	runSwarm := func(args ...string) string {
		t.Helper()
		output, err := h.RunSBWithDockerSocket(ctx, h.Manager(), testRuntimeImage, swarmEnv, args...)
		if err != nil {
			t.Fatalf("swarm %v: %v: %s", args, err, output)
		}
		var result []string
		for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
			if !strings.HasPrefix(line, "job: ") {
				result = append(result, line)
			}
		}
		return strings.Join(result, "\n")
	}
	swarmEnv["SB_REPOSITORY"] = "s3:" + h.MinIOEndpoint() + "/sbtest-repository/swarm"
	if got := runSwarm("init"); got != "Repository initialized." {
		t.Fatalf("first swarm init = %q", got)
	}
	if got := runSwarm("init"); got != "Repository already initialized." {
		t.Fatalf("second swarm init = %q", got)
	}
	swarmEnv["SB_REPOSITORY"] = repository
	for _, args := range [][]string{{"ls"}, {"status"}, {"snapshots", "volume:missing"}} {
		direct, swarm := runDirect(args...), runSwarm(args...)
		if direct != swarm {
			t.Errorf("%v output differs: direct %q, swarm %q", args, direct, swarm)
		}
	}
	seed := func(name string) {
		t.Helper()
		if output, err := h.execNode(ctx, h.Manager(), "docker", "volume", "create",
			"--label", "backup.enable=true", name); err != nil {
			t.Fatalf("create test volume: %v: %s", err, output)
		}
		if output, err := h.execNode(ctx, h.Manager(), "sh", "-c",
			"printf integration-content > \"$1\"", "sh", "/var/lib/docker/volumes/"+name+"/_data/data"); err != nil {
			t.Fatalf("write test volume: %v: %s", err, output)
		}
		tags, err := snapshot.BuildTags(snapshot.Metadata{
			Target: "volume:" + name, Node: "integration-node", Kind: snapshot.KindBackup,
			Retention: config.Retention{Daily: 7, Weekly: 4}, Consistency: config.ConsistencyCrash,
			Labels: map[string]string{"backup.enable": "true"},
		})
		if err != nil {
			t.Fatalf("build snapshot tags: %v", err)
		}
		source := "/source/volumes/" + name + "/_data"
		backup := []string{
			"docker", "run", "--rm", "--pull=never",
			"--tmpfs", "/tmp",
			"--env", "AWS_ACCESS_KEY_ID=" + accessKey,
			"--env", "AWS_SECRET_ACCESS_KEY=" + secretKey,
			"--env", "RESTIC_PASSWORD=disposable-repository-password",
			"--volume", name + ":" + source + ":ro",
			"--entrypoint", "/usr/local/bin/restic", testRuntimeImage,
			"-r", repository, "-o", "s3.bucket-lookup=path", "backup",
		}
		for _, tag := range tags {
			backup = append(backup, "--tag", tag)
		}
		backup = append(backup, source)
		if output, err := h.execNode(ctx, h.Manager(), backup...); err != nil {
			t.Fatalf("seed test snapshot: %v: %s", err, output)
		}
	}
	seed("integration-volume")
	for _, args := range [][]string{{"ls"}, {"status"}, {"snapshots", "volume:integration-volume"}} {
		direct, swarm := runDirect(args...), runSwarm(args...)
		if direct != swarm {
			t.Errorf("%v output differs: direct %q, swarm %q", args, direct, swarm)
		}
		if len(strings.Split(direct, "\n")) < 2 {
			t.Errorf("%v did not report the backup: %q", args, direct)
		}
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "volume", "create",
		"--label", "backup.enable=true", "backup-volume"); err != nil {
		t.Fatalf("create backup volume: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "sh", "-c",
		"printf live-backup > /var/lib/docker/volumes/backup-volume/_data/data && chown 1001:1001 /var/lib/docker/volumes/backup-volume/_data/data && chmod 600 /var/lib/docker/volumes/backup-volume/_data/data"); err != nil {
		t.Fatalf("write backup volume: %v: %s", err, output)
	}
	node, err := h.execNode(ctx, h.Manager(), "docker", "info", "--format", "{{.Name}}")
	if err != nil {
		t.Fatalf("inspect backup node: %v", err)
	}
	nodeName := strings.TrimSpace(string(node))
	if got := runSwarm("backup", "now", "--node", nodeName,
		"--target", "volume:backup-volume"); !strings.Contains(got, "inactive=1") {
		t.Fatalf("inactive backup summary = %q", got)
	}
	if got := runDirect("snapshots", "volume:backup-volume"); len(strings.Split(got, "\n")) != 1 {
		t.Fatalf("inactive volume was backed up without opt-in: %q", got)
	}
	if got := runSwarm("backup", "now", "--node", nodeName,
		"--target", "volume:backup-volume", "--include-inactive"); !strings.Contains(got, "succeeded=1") {
		t.Fatalf("backup summary = %q", got)
	}
	before := runDirect("snapshots", "volume:backup-volume")
	if len(strings.Split(before, "\n")) != 2 {
		t.Fatalf("backup snapshot not found: %q", before)
	}
	snapshotID := strings.Fields(strings.Split(before, "\n")[1])[0]
	contents, err := h.execNode(ctx, h.Manager(), "docker", "run", "--rm", "--pull=never",
		"--tmpfs", "/tmp",
		"--env", "AWS_ACCESS_KEY_ID="+accessKey,
		"--env", "AWS_SECRET_ACCESS_KEY="+secretKey,
		"--env", "RESTIC_PASSWORD=disposable-repository-password",
		"--entrypoint", "/usr/local/bin/restic", testRuntimeImage,
		"-r", repository, "-o", "s3.bucket-lookup=path",
		"dump", snapshotID, "/source/volumes/backup-volume/_data/data")
	if err != nil || string(contents) != "live-backup" {
		t.Fatalf("backed-up file content = %q, error = %v", contents, err)
	}
	if output, err := h.execNode(ctx, h.Manager(), "sh", "-c",
		"mkdir -p /tmp/sb-lookalike/backup-volume/_data && printf wrong > /tmp/sb-lookalike/backup-volume/_data/data"); err != nil {
		t.Fatalf("create lookalike source: %v: %s", err, output)
	}
	swarmEnv["SB_VOLUME_ROOT"] = "/tmp/sb-lookalike"
	output, err := h.RunSBWithDockerSocket(ctx, h.Manager(), testRuntimeImage, swarmEnv,
		"backup", "now", "--node", nodeName, "--target", "volume:backup-volume", "--include-inactive")
	if err == nil || !strings.Contains(string(output), "does not match Docker volume mountpoint") {
		t.Fatalf("lookalike source was not refused: %v: %s", err, output)
	}
	if got := runDirect("snapshots", "volume:backup-volume"); got != before {
		t.Fatalf("lookalike source created a snapshot: before %q, after %q", before, got)
	}
	if output, err := h.execNode(ctx, h.Manager(), "sh", "-c",
		"mkdir -p /tmp/sb-volume-alias && mount --bind /var/lib/docker/volumes /tmp/sb-volume-alias"); err != nil {
		t.Fatalf("create source bind alias: %v: %s", err, output)
	}
	swarmEnv["SB_VOLUME_ROOT"] = "/tmp/sb-volume-alias"
	if got := runSwarm("backup", "now", "--node", nodeName,
		"--target", "volume:backup-volume", "--include-inactive"); !strings.Contains(got, "succeeded=1") {
		t.Fatalf("bind-alias backup summary = %q", got)
	}
	delete(swarmEnv, "SB_VOLUME_ROOT")
	if got := runDirect("snapshots", "volume:backup-volume"); len(strings.Split(got, "\n")) != 3 {
		t.Fatalf("bind-alias backup snapshot not found: %q", got)
	}
	verifyPostBackupMismatch(t, ctx, h, nodeName, swarmEnv, runDirect)
	verifyInterruptedBackupRerun(t, ctx, h, nodeName, repository, swarmEnv, runDirect)
	if output, err := h.execNode(ctx, h.Manager(), "docker", "volume", "create",
		"--label", "backup.enable=true", "--label", "backup.exclude=/root-excluded;skip.tmp", "exclude-volume"); err != nil {
		t.Fatalf("create exclude volume: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "sh", "-c",
		"cd /var/lib/docker/volumes/exclude-volume/_data && "+
			"mkdir -p nested/root-excluded cache && "+
			"printf root > root-excluded && printf nested > nested/root-excluded/kept && "+
			"printf skip > skip.tmp && printf skip > nested/skip.tmp && "+
			"printf 'Signature: 8a477f597d28d172789f06886806bc55\\n' > cache/CACHEDIR.TAG && "+
			"printf cached > cache/data && ln -s cache/data link"); err != nil {
		t.Fatalf("prepare exclusion fixture: %v: %s", err, output)
	}
	if got := runSwarm("backup", "now", "--node", nodeName,
		"--target", "volume:exclude-volume", "--include-inactive"); !strings.Contains(got, "succeeded=1") {
		t.Fatalf("exclusion backup summary = %q", got)
	}
	excludeSnapshots := runDirect("snapshots", "volume:exclude-volume")
	excludeLines := strings.Split(excludeSnapshots, "\n")
	if len(excludeLines) != 2 {
		t.Fatalf("exclusion backup snapshot not found: %q", excludeSnapshots)
	}
	excludeSnapshot := strings.Fields(excludeLines[1])[0]
	listing, err := h.execNode(ctx, h.Manager(), "docker", "run", "--rm", "--pull=never",
		"--tmpfs", "/tmp",
		"--env", "AWS_ACCESS_KEY_ID="+accessKey,
		"--env", "AWS_SECRET_ACCESS_KEY="+secretKey,
		"--env", "RESTIC_PASSWORD=disposable-repository-password",
		"--entrypoint", "/usr/local/bin/restic", testRuntimeImage,
		"-r", repository, "-o", "s3.bucket-lookup=path", "ls", "--json", excludeSnapshot)
	if err != nil {
		t.Fatalf("inspect exclusion snapshot: %v: %s", err, listing)
	}
	sourcePrefix := "/source/volumes/exclude-volume/_data/"
	for _, present := range []string{"nested/root-excluded/kept", "cache/CACHEDIR.TAG", "cache/data"} {
		if !strings.Contains(string(listing), sourcePrefix+present) {
			t.Errorf("snapshot omitted %s: %s", present, listing)
		}
	}
	for _, absent := range []string{"root-excluded", "skip.tmp", "nested/skip.tmp"} {
		if strings.Contains(string(listing), `"path":"`+sourcePrefix+absent+`"`) {
			t.Errorf("snapshot included excluded %s: %s", absent, listing)
		}
	}
	var symlinkFound bool
	for _, line := range strings.Split(string(listing), "\n") {
		if strings.Contains(line, `"type":"symlink"`) &&
			strings.Contains(line, `"path":"`+sourcePrefix+`link"`) {
			symlinkFound = true
		}
	}
	if !symlinkFound {
		t.Fatalf("snapshot did not preserve the fixture symlink: %s", listing)
	}
	worker := h.Workers()[0]
	workerName, err := h.execNode(ctx, worker, "docker", "info", "--format", "{{.Name}}")
	if err != nil {
		t.Fatalf("inspect restore worker: %v", err)
	}
	for _, test := range []struct {
		target string
		want   string
	}{
		{target: "volume:integration-volume", want: "does not contain volume-root metadata"},
		{target: "volume:missing", want: "restore snapshot not found"},
	} {
		output, err := h.RunSBWithDockerSocket(ctx, h.Manager(), testRuntimeImage, swarmEnv,
			"restore", test.target, "--node", strings.TrimSpace(string(workerName)), "--as", "refused-restore")
		if err == nil || !strings.Contains(string(output), test.want) {
			t.Fatalf("restore %s was not refused: %v: %s", test.target, err, output)
		}
		if _, err := h.execNode(ctx, worker, "docker", "volume", "inspect", "refused-restore"); err == nil {
			t.Fatalf("refused restore %s created a destination", test.target)
		}
	}
	for _, test := range []struct {
		args []string
		want string
	}{
		{args: []string{"--safety-copy"}, want: "--safety-copy requires --overwrite"},
		{args: []string{"--from-node", "no-such-source"}, want: "restore snapshot not found"},
	} {
		args := []string{"restore", "volume:backup-volume", "--node",
			strings.TrimSpace(string(workerName)), "--as", "refused-restore"}
		output, err := h.RunSBWithDockerSocket(ctx, h.Manager(), testRuntimeImage, swarmEnv, append(args, test.args...)...)
		if err == nil || !strings.Contains(string(output), test.want) {
			t.Fatalf("restore %v was not refused: %v: %s", test.args, err, output)
		}
		if _, err := h.execNode(ctx, worker, "docker", "volume", "inspect", "refused-restore"); err == nil {
			t.Fatalf("refused restore %v created a destination", test.args)
		}
	}
	restoreArgs := []string{"restore", "volume:backup-volume", "--node",
		strings.TrimSpace(string(workerName)), "--as", "restored-volume"}
	runSwarm(append(append([]string(nil), restoreArgs...), "--dry-run")...)
	if _, err := h.execNode(ctx, worker, "docker", "volume", "inspect", "restored-volume"); err == nil {
		t.Fatal("restore dry-run created the destination volume")
	}
	runSwarm(restoreArgs...)
	restoredLabel, err := h.execNode(ctx, worker, "docker", "volume", "inspect",
		"--format", `{{index .Labels "backup.enable"}}`, "restored-volume")
	if err != nil || strings.TrimSpace(string(restoredLabel)) != "true" {
		t.Fatalf("restored volume did not receive snapshot labels: %v: %s", err, restoredLabel)
	}
	sourceInfo, err := h.execNode(ctx, h.Manager(), "sh", "-c",
		"cat \"$1\" && printf '\\n' && stat -c '%u:%g %a %Y %s' \"$1\"", "sh",
		"/var/lib/docker/volumes/backup-volume/_data/data")
	if err != nil {
		t.Fatalf("inspect source file: %v", err)
	}
	restoredInfo, err := h.execNode(ctx, worker, "sh", "-c",
		"cat \"$1\" && printf '\\n' && stat -c '%u:%g %a %Y %s' \"$1\"", "sh",
		"/var/lib/docker/volumes/restored-volume/_data/data")
	if err != nil || string(restoredInfo) != string(sourceInfo) {
		t.Fatalf("restored file differs: source %q, restored %q, error %v", sourceInfo, restoredInfo, err)
	}
	waitForRestoreJobs := func() {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			containers, err := h.execNode(ctx, worker, "docker", "ps", "-aq", "--filter", "volume=restored-volume")
			if err != nil {
				t.Fatalf("inspect restore volume consumers: %v", err)
			}
			if len(strings.TrimSpace(string(containers))) == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("restore task containers did not release volume: %s", containers)
			}
			time.Sleep(time.Second)
		}
	}
	waitForRestoreJobs()
	output, err = h.RunSBWithDockerSocket(ctx, h.Manager(), testRuntimeImage, swarmEnv, restoreArgs...)
	if err == nil || !strings.Contains(string(output), "restore destination is not empty") {
		t.Fatalf("nonempty restore destination was not refused: %v: %s", err, output)
	}
	waitForRestoreJobs()
	container, err := h.execNode(ctx, worker, "docker", "create", "--pull=never",
		"--volume", "restored-volume:/data", testJobImage)
	if err != nil {
		t.Fatalf("create stopped volume consumer: %v: %s", err, container)
	}
	dryRun := runSwarm(append(append([]string(nil), restoreArgs...), "--dry-run")...)
	for _, field := range []string{
		"volume_exists=true", "volume_empty=false", "source_verified=true", "preconditions=would-refuse",
		strings.TrimSpace(string(container)),
	} {
		if !strings.Contains(dryRun, field) {
			t.Fatalf("restore dry-run omitted %q: %s", field, dryRun)
		}
	}
	output, err = h.RunSBWithDockerSocket(ctx, h.Manager(), testRuntimeImage, swarmEnv,
		append(append([]string(nil), restoreArgs...), "--overwrite")...)
	if err == nil || !strings.Contains(string(output), "restore destination is in use") ||
		!strings.Contains(string(output), strings.TrimSpace(string(container))) {
		t.Fatalf("stopped volume consumer was not refused: %v: %s", err, output)
	}
	afterRefusals, err := h.execNode(ctx, worker, "sh", "-c",
		"cat \"$1\" && printf '\\n' && stat -c '%u:%g %a %Y %s' \"$1\"", "sh",
		"/var/lib/docker/volumes/restored-volume/_data/data")
	if err != nil || string(afterRefusals) != string(restoredInfo) {
		t.Fatalf("refused restore changed destination: %v: %s", err, afterRefusals)
	}
	runSwarm(append(append([]string(nil), restoreArgs...), "--overwrite", "--force")...)
	if output, err := h.execNode(ctx, worker, "docker", "rm", strings.TrimSpace(string(container))); err != nil {
		t.Fatalf("remove stopped volume consumer: %v: %s", err, output)
	}
	afterForcedRestore, err := h.execNode(ctx, worker, "sh", "-c",
		"cat \"$1\" && printf '\\n' && stat -c '%u:%g %a %Y %s' \"$1\"", "sh",
		"/var/lib/docker/volumes/restored-volume/_data/data")
	if err != nil || string(afterForcedRestore) != string(sourceInfo) {
		t.Fatalf("forced restore differs: %v: %s", err, afterForcedRestore)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "volume", "create",
		"--label", "backup.enable=true", "fidelity-volume"); err != nil {
		t.Fatalf("create fidelity volume: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "rmdir",
		"/var/lib/docker/volumes/fidelity-volume/_data"); err != nil {
		t.Fatalf("prepare fidelity volume: %v: %s", err, output)
	}
	manifest, err := h.execNode(ctx, h.Manager(), "docker", "run", "--rm", "--pull=never",
		"--privileged", "--network", "none",
		"--volume", "/var/lib/docker/volumes/fidelity-volume:/fixture",
		"--entrypoint", "/usr/local/bin/sb-fixture", testJobImage, "generate", "/fixture/_data")
	if err != nil {
		t.Fatalf("generate fidelity fixture: %v: %s", err, manifest)
	}
	if got := runSwarm("backup", "now", "--node", nodeName,
		"--target", "volume:fidelity-volume", "--include-inactive"); !strings.Contains(got, "succeeded=1") {
		t.Fatalf("fidelity backup summary = %q", got)
	}
	runSwarm("restore", "volume:fidelity-volume", "--node",
		strings.TrimSpace(string(workerName)), "--as", "fidelity-restored")
	output, err = h.execNode(ctx, worker, "docker", "run", "--rm", "--pull=never",
		"--privileged", "--network", "none",
		"--volume", "fidelity-restored:/fixture:ro",
		"--env", "SB_FIXTURE_MANIFEST="+base64.StdEncoding.EncodeToString(manifest),
		"--entrypoint", "/usr/local/bin/sb-fixture", testJobImage, "compare", "/fixture")
	if err != nil {
		t.Fatalf("compare cross-node fidelity fixture: %v: %s", err, output)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		containers, err := h.execNode(ctx, worker, "docker", "ps", "-aq", "--filter", "volume=fidelity-restored")
		if err != nil {
			t.Fatalf("inspect fidelity volume consumers: %v", err)
		}
		if len(strings.TrimSpace(string(containers))) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("restore task containers did not release fidelity volume: %s", containers)
		}
		time.Sleep(time.Second)
	}
	if got := runSwarm("relabel", "fidelity-restored", "--node",
		strings.TrimSpace(string(workerName)), "--set", "backup.retention=14/8"); !strings.Contains(got, "metadata_verified=true") {
		t.Fatalf("relabel fidelity volume = %q", got)
	}
	labels, err := h.execNode(ctx, worker, "docker", "volume", "inspect",
		"--format", `{{index .Labels "backup.retention"}}`, "fidelity-restored")
	if err != nil || strings.TrimSpace(string(labels)) != "14/8" {
		t.Fatalf("relabel retention = %q, error = %v", labels, err)
	}
	output, err = h.execNode(ctx, worker, "docker", "run", "--rm", "--pull=never",
		"--privileged", "--network", "none",
		"--volume", "fidelity-restored:/fixture:ro",
		"--env", "SB_FIXTURE_MANIFEST="+base64.StdEncoding.EncodeToString(manifest),
		"--entrypoint", "/usr/local/bin/sb-fixture", testJobImage, "compare", "/fixture")
	if err != nil {
		t.Fatalf("compare relabeled fidelity fixture: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "volume", "create", "relabel-volume"); err != nil {
		t.Fatalf("create unlabeled volume: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "sh", "-c",
		"printf unlabeled-data > /var/lib/docker/volumes/relabel-volume/_data/data"); err != nil {
		t.Fatalf("write unlabeled volume: %v: %s", err, output)
	}
	if got := runSwarm("relabel", "relabel-volume", "--node", nodeName,
		"--set", "backup.enable=true"); !strings.Contains(got, "metadata_verified=true") {
		t.Fatalf("opt in unlabeled volume = %q", got)
	}
	labels, err = h.execNode(ctx, h.Manager(), "docker", "volume", "inspect",
		"--format", `{{index .Labels "backup.enable"}}`, "relabel-volume")
	if err != nil || strings.TrimSpace(string(labels)) != "true" {
		t.Fatalf("relabel opt-in = %q, error = %v", labels, err)
	}
	output, err = h.execNode(ctx, h.Manager(), "cat", "/var/lib/docker/volumes/relabel-volume/_data/data")
	if err != nil || string(output) != "unlabeled-data" {
		t.Fatalf("relabeled data = %q, error = %v", output, err)
	}
	if output, err := h.execNode(ctx, h.Manager(), "docker", "volume", "create", "relabel-recovery"); err != nil {
		t.Fatalf("create recovery volume: %v: %s", err, output)
	}
	if output, err := h.execNode(ctx, h.Manager(), "sh", "-c",
		"printf recoverable-data > /var/lib/docker/volumes/relabel-recovery/_data/data && "+
			"printf relabel-recovery > /var/lib/docker/volumes/.swarm-backup-test-fail-relabel"); err != nil {
		t.Fatalf("prepare relabel failure injection: %v: %s", err, output)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if output, err := h.execNode(cleanupCtx, h.Manager(), "rm",
			"-f", "/var/lib/docker/volumes/.swarm-backup-test-fail-relabel"); err != nil {
			t.Errorf("remove relabel injection marker: %v: %s", err, output)
		}
	})
	swarmEnv["SB_JOB_IMAGE"] = testJobImage
	output, err = h.RunSBWithDockerSocket(ctx, h.Manager(), testRuntimeImage, swarmEnv,
		"relabel", "relabel-recovery", "--node", nodeName, "--set", "backup.enable=true")
	swarmEnv["SB_JOB_IMAGE"] = testRuntimeImage
	if err == nil || !strings.Contains(string(output), "injected failure after relabel volume removal") {
		t.Fatalf("relabel failure was not injected: %v: %s", err, output)
	}
	if _, err := h.execNode(ctx, h.Manager(), "docker", "volume", "inspect", "relabel-recovery"); err == nil {
		t.Fatal("injected relabel failure did not remove the original volume")
	}
	var recoveryCommand []string
	for _, line := range strings.Split(string(output), "\n") {
		if _, command, ok := strings.Cut(line, "restore it with: "); ok {
			recoveryCommand = strings.Fields(command)
		}
	}
	if len(recoveryCommand) < 2 || recoveryCommand[0] != "sb" {
		t.Fatalf("relabel failure omitted a recovery command: %s", output)
	}
	runSwarm(recoveryCommand[1:]...)
	output, err = h.execNode(ctx, h.Manager(), "cat", "/var/lib/docker/volumes/relabel-recovery/_data/data")
	if err != nil || string(output) != "recoverable-data" {
		t.Fatalf("relabel recovery did not restore data: %v: %s", err, output)
	}
	cleanupDeadline := time.Now().Add(60 * time.Second)
	for {
		containers, err := h.execNode(ctx, h.Manager(), "docker", "ps", "-aq", "--filter", "volume=relabel-recovery")
		if err != nil {
			t.Fatalf("inspect recovery job cleanup: %v: %s", err, containers)
		}
		if len(strings.Fields(string(containers))) == 0 {
			break
		}
		if time.Now().After(cleanupDeadline) {
			t.Fatalf("recovery job container still holds the volume: %s", containers)
		}
		time.Sleep(time.Second)
	}
	if got := runSwarm("relabel", "relabel-recovery", "--node", nodeName,
		"--set", "backup.enable=true"); !strings.Contains(got, "relabel-recovery") {
		t.Fatalf("relabel retry failed: %s", got)
	}
	output, err = h.execNode(ctx, h.Manager(), "cat", "/var/lib/docker/volumes/relabel-recovery/_data/data")
	if err != nil || string(output) != "recoverable-data" {
		t.Fatalf("relabel retry changed recovered data: %v: %s", err, output)
	}
	output, err = h.execNode(ctx, h.Manager(), "docker", "volume", "inspect",
		"--format", `{{index .Labels "backup.enable"}}`, "relabel-recovery")
	if err != nil || strings.TrimSpace(string(output)) != "true" {
		t.Fatalf("relabel retry did not apply labels: %v: %s", err, output)
	}
	seed("other-volume")
	if got := runSwarm("forget-target", "volume:integration-volume", "--yes"); got !=
		"Forgot 1 snapshots for volume:integration-volume." {
		t.Fatalf("forget target = %q", got)
	}
	if got := runSwarm("forget-target", "volume:integration-volume", "--yes"); got !=
		"Forgot 0 snapshots for volume:integration-volume." {
		t.Fatalf("repeated forget target = %q", got)
	}
	if got := runDirect("ls"); strings.Contains(got, "volume:integration-volume") ||
		!strings.Contains(got, "volume:other-volume") {
		t.Fatalf("target-scoped forget left unexpected targets: %q", got)
	}
	verifyStackDeployment(t, ctx, h, repository, nodeName, runSwarm, runDirect)
}
