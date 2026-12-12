package command

import "testing"

func TestParseRestoreArgs(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr bool
	}{
		{name: "minimal", args: []string{"restore", "volume:db", "--node", "worker-a"}},
		{name: "full options", args: []string{
			"restore", "volume:db", "--node", "worker-a", "--snapshot", "0123456789abcdef",
			"--from-node", "worker-b", "--as", "db-copy", "--dry-run", "--overwrite", "--safety-copy",
		}},
		{name: "missing node", args: []string{"restore", "volume:db"}, wantErr: true},
		{name: "invalid target", args: []string{"restore", "volume:../db", "--node", "worker-a"}, wantErr: true},
		{name: "invalid snapshot", args: []string{"restore", "volume:db", "--node", "worker-a", "--snapshot", "short"}, wantErr: true},
		{name: "duplicate flag", args: []string{"restore", "volume:db", "--node", "worker-a", "--node", "worker-b"}, wantErr: true},
		{name: "unsafe hostname", args: []string{"restore", "volume:db", "--node", "worker-a|x"}, wantErr: true},
		{name: "invalid new name", args: []string{"restore", "volume:db", "--node", "worker-a", "--as", "../other"}, wantErr: true},
		{name: "same destination name", args: []string{"restore", "volume:db", "--node", "worker-a", "--as", "db"}, wantErr: true},
		{name: "unknown flag", args: []string{"restore", "volume:db", "--node", "worker-a", "--all"}, wantErr: true},
		{name: "safety copy requires overwrite", args: []string{
			"restore", "volume:db", "--node", "worker-a", "--safety-copy",
		}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseRestoreArgs(test.args)
			if (err != nil) != test.wantErr {
				t.Fatalf("parseRestoreArgs(%v) error = %v, wantErr %t", test.args, err, test.wantErr)
			}
		})
	}
}
