package selector_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kravlab/hostrunner/internal/selector"
)

const (
	workspace = "/home/u/app"
	// configFile is the config whose container has the devcontainer id
	// bothDefaultLabelsID together with workspace.
	configFile = "/home/u/app/.devcontainer/devcontainer.json"
	// The ids below are DevcontainerID's known values from
	// TestDevcontainerIDMatchesTheDevcontainerTooling.
	localFolderOnlyID   = "0lmrsub9s2fk6f6ccnghbpj90et0ggel5j0q1i5n01q9t7fiimj8"
	bothDefaultLabelsID = "1nes5920mmbiqp8b5fijl7tu4vaqscdt4a75v9cup3fsoks3nmn7"
	customIDLabelsID    = "1l1vcbhnf2noeha0apk1v2a0gusts4jkqv0jn7jbj9cv560f8bj9"
)

// pickCase is a container, by its labels, and whether the selector
// under test picks it.
type pickCase struct {
	name   string
	labels map[string]string
	want   bool
}

// assertPicks builds a selector from the given settings and checks
// each case against it.
func assertPicks(t *testing.T, idLabels []string, configFile, devcontainerID string, cases []pickCase) {
	t.Helper()
	s, err := selector.New(workspace, idLabels, configFile, devcontainerID)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := s.Picks(c.labels); got != c.want {
				t.Errorf("Picks(%v) = %v, want %v", c.labels, got, c.want)
			}
		})
	}
}

func TestNew(t *testing.T) {
	tests := []struct {
		name           string
		idLabels       []string
		devcontainerID string
		wantErr        bool
	}{
		{name: "no settings"},
		{name: "the same id label twice", idLabels: []string{"app=agent", "app=agent"}},
		{name: "an equals sign in a value", idLabels: []string{"k=a=b"}},
		{name: "a devcontainer id", devcontainerID: bothDefaultLabelsID},
		{name: "an id label without an equals sign", idLabels: []string{"app"}, wantErr: true},
		{name: "an id label with an empty name", idLabels: []string{"=agent"}, wantErr: true},
		{name: "two values for one id label", idLabels: []string{"app=agent", "app=other"}, wantErr: true},
		{name: "a devcontainer id of the wrong length", devcontainerID: bothDefaultLabelsID[1:], wantErr: true},
		{name: "a devcontainer id with an uppercase character", devcontainerID: "1NES5920mmbiqp8b5fijl7tu4vaqscdt4a75v9cup3fsoks3nmn7", wantErr: true},
		{name: "a devcontainer id with a character past v", devcontainerID: "1wes5920mmbiqp8b5fijl7tu4vaqscdt4a75v9cup3fsoks3nmn7", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := selector.New(workspace, tt.idLabels, "", tt.devcontainerID)
			if gotErr := err != nil; gotErr != tt.wantErr {
				t.Errorf("New(%q, %q, \"\", %q) = %v, want an error: %v", workspace, tt.idLabels, tt.devcontainerID, err, tt.wantErr)
			}
		})
	}
}

func TestPicksWithoutSettingsTheWorkspaceContainers(t *testing.T) {
	assertPicks(t, nil, "", "", []pickCase{
		{
			name:   "a container of the workspace",
			labels: map[string]string{"devcontainer.local_folder": workspace},
			want:   true,
		},
		{
			name:   "a container of another workspace",
			labels: map[string]string{"devcontainer.local_folder": "/home/u/other"},
			want:   false,
		},
		{
			name:   "a container without the local folder label",
			labels: map[string]string{"app": "agent"},
			want:   false,
		},
	})
}

func TestPicksWithIDLabelsInPlaceOfTheLocalFolderLabel(t *testing.T) {
	assertPicks(t, []string{"app=agent", "zeta=1"}, "", "", []pickCase{
		{
			name:   "a container with the id labels and no local folder label",
			labels: map[string]string{"app": "agent", "zeta": "1"},
			want:   true,
		},
		{
			name:   "a container of another workspace with the id labels",
			labels: map[string]string{"app": "agent", "zeta": "1", "devcontainer.local_folder": "/home/u/other"},
			want:   true,
		},
		{
			name:   "a container of the workspace missing an id label",
			labels: map[string]string{"app": "agent", "devcontainer.local_folder": workspace},
			want:   false,
		},
		{
			name:   "a container with another value of an id label",
			labels: map[string]string{"app": "agent", "zeta": "2"},
			want:   false,
		},
	})
}

func TestPicksWithConfigFileBesideTheLocalFolderLabel(t *testing.T) {
	assertPicks(t, nil, configFile, "", []pickCase{
		{
			name:   "a container of the workspace and the config",
			labels: map[string]string{"devcontainer.local_folder": workspace, "devcontainer.config_file": configFile},
			want:   true,
		},
		{
			name:   "a container of the workspace and another config",
			labels: map[string]string{"devcontainer.local_folder": workspace, "devcontainer.config_file": "/home/u/app/.devcontainer/agent/devcontainer.json"},
			want:   false,
		},
		{
			name:   "a container of the workspace without a config label",
			labels: map[string]string{"devcontainer.local_folder": workspace},
			want:   false,
		},
		{
			name:   "a container of another workspace and the same config",
			labels: map[string]string{"devcontainer.local_folder": "/home/u/other", "devcontainer.config_file": configFile},
			want:   false,
		},
	})
}

func TestPicksByTheDevcontainerIDOfTheDefaultLabels(t *testing.T) {
	t.Run("local folder only", func(t *testing.T) {
		assertPicks(t, nil, "", localFolderOnlyID, []pickCase{
			{
				name:   "the container of the id",
				labels: map[string]string{"devcontainer.local_folder": workspace},
				want:   true,
			},
		})
	})
	t.Run("both default labels", func(t *testing.T) {
		assertPicks(t, nil, "", bothDefaultLabelsID, []pickCase{
			{
				name:   "the container of the id",
				labels: map[string]string{"devcontainer.local_folder": workspace, "devcontainer.config_file": configFile},
				want:   true,
			},
			{
				name:   "a container of another config",
				labels: map[string]string{"devcontainer.local_folder": workspace, "devcontainer.config_file": "/home/u/app/.devcontainer/agent/devcontainer.json"},
				want:   false,
			},
			{
				name:   "a container without a config label",
				labels: map[string]string{"devcontainer.local_folder": workspace},
				want:   false,
			},
		})
	})
}

func TestPicksByTheDevcontainerIDOfTheIDLabels(t *testing.T) {
	container := map[string]string{"app": "agent", "zeta": "1", "devcontainer.local_folder": workspace}
	t.Run("the id of the id labels", func(t *testing.T) {
		assertPicks(t, []string{"zeta=1", "app=agent"}, "", customIDLabelsID, []pickCase{
			{name: "the container of the id", labels: container, want: true},
		})
	})
	t.Run("another id", func(t *testing.T) {
		assertPicks(t, []string{"zeta=1", "app=agent"}, "", localFolderOnlyID, []pickCase{
			{name: "the container with the id labels", labels: container, want: false},
		})
	})
}

func TestPicksWithDevcontainerIDOnlyTheWorkspaceContainers(t *testing.T) {
	s, err := selector.New("/home/u/other", nil, "", localFolderOnlyID)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	labels := map[string]string{"devcontainer.local_folder": workspace}
	if s.Picks(labels) {
		t.Errorf("Picks(%v) = true for a container of another workspace with the id", labels)
	}
}

func TestPicksWithAllSettingsWhenEveryConditionHolds(t *testing.T) {
	idLabels := []string{"zeta=1", "app=agent"}
	assertPicks(t, idLabels, configFile, customIDLabelsID, []pickCase{
		{
			name:   "a container meeting every condition",
			labels: map[string]string{"zeta": "1", "app": "agent", "devcontainer.config_file": configFile},
			want:   true,
		},
		{
			name:   "a container of another config",
			labels: map[string]string{"zeta": "1", "app": "agent", "devcontainer.config_file": "/home/u/app/.devcontainer/agent/devcontainer.json"},
			want:   false,
		},
		{
			name:   "a container missing an id label",
			labels: map[string]string{"app": "agent", "devcontainer.config_file": configFile},
			want:   false,
		},
	})
	assertPicks(t, idLabels, configFile, localFolderOnlyID, []pickCase{
		{
			name:   "a container with the labels and another id",
			labels: map[string]string{"zeta": "1", "app": "agent", "devcontainer.config_file": configFile},
			want:   false,
		},
	})
}

// symlinkedConfig creates a config file in a temporary directory and a
// symlink to that directory, and returns the config's path through the
// real directory and through the symlink.
func symlinkedConfig(t *testing.T) (realPath, linkedPath string) {
	t.Helper()
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realPath = filepath.Join(realDir, "devcontainer.json")
	if err := os.WriteFile(realPath, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(dir, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	return realPath, filepath.Join(linkDir, "devcontainer.json")
}

func TestPicksMatchesTheConfigFileByItsRealPath(t *testing.T) {
	realPath, linkedPath := symlinkedConfig(t)
	container := func(configFile string) map[string]string {
		return map[string]string{"devcontainer.local_folder": workspace, "devcontainer.config_file": configFile}
	}
	t.Run("label through a symlink, real path given", func(t *testing.T) {
		assertPicks(t, nil, realPath, "", []pickCase{
			{name: "picked", labels: container(linkedPath), want: true},
		})
	})
	t.Run("real path label, path through a symlink given", func(t *testing.T) {
		assertPicks(t, nil, linkedPath, "", []pickCase{
			{name: "picked", labels: container(realPath), want: true},
		})
	})
	t.Run("a config file id label through a symlink", func(t *testing.T) {
		assertPicks(t, []string{"devcontainer.config_file=" + linkedPath}, "", "", []pickCase{
			{name: "picked", labels: map[string]string{"devcontainer.config_file": realPath}, want: true},
		})
	})
	t.Run("a path that does not exist", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing", "devcontainer.json")
		assertPicks(t, nil, missing, "", []pickCase{
			{name: "the same path", labels: container(missing), want: true},
			{name: "another missing path", labels: container(missing + ".other"), want: false},
			{name: "an existing path", labels: container(realPath), want: false},
		})
	})
}

func TestLabelFilterString(t *testing.T) {
	tests := []struct {
		name   string
		filter selector.LabelFilter
		want   string
	}{
		{"a label with a value", selector.LabelFilter{Name: "app", Value: "agent"}, "app=agent"},
		{"a label with any value", selector.LabelFilter{Name: "app", Value: "ignored", AnyValue: true}, "app"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.filter.String(); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFilter(t *testing.T) {
	tests := []struct {
		name       string
		idLabels   []string
		configFile string
		want       selector.LabelFilter
	}{
		{
			name: "without settings",
			want: selector.LabelFilter{Name: "devcontainer.local_folder", Value: "/home/u/app"},
		},
		{
			name:     "with id labels",
			idLabels: []string{"zeta=1", "app=agent"},
			want:     selector.LabelFilter{Name: "zeta", Value: "1"},
		},
		{
			name:       "with a config file and no id labels",
			configFile: configFile,
			want:       selector.LabelFilter{Name: "devcontainer.local_folder", Value: "/home/u/app"},
		},
		{
			name:     "with only a config file id label",
			idLabels: []string{"devcontainer.config_file=/home/u/app/.devcontainer/devcontainer.json"},
			want:     selector.LabelFilter{Name: "devcontainer.config_file", AnyValue: true},
		},
		{
			name:     "with a config file id label before another",
			idLabels: []string{"devcontainer.config_file=/home/u/app/.devcontainer/devcontainer.json", "app=agent"},
			want:     selector.LabelFilter{Name: "app", Value: "agent"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := selector.New(workspace, tt.idLabels, tt.configFile, "")
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if got := s.Filter(); got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestDefault(t *testing.T) {
	tests := []struct {
		name           string
		idLabels       []string
		configFile     string
		devcontainerID string
		want           bool
	}{
		{name: "no settings", want: true},
		{name: "empty id labels", idLabels: []string{}, want: true},
		{name: "an id label", idLabels: []string{"app=agent"}, want: false},
		{name: "a config file", configFile: configFile, want: false},
		{name: "a devcontainer id", devcontainerID: localFolderOnlyID, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := selector.New(workspace, tt.idLabels, tt.configFile, tt.devcontainerID)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if got := s.Default(); got != tt.want {
				t.Errorf("Default() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDevcontainerIDOf(t *testing.T) {
	tests := []struct {
		name     string
		idLabels []string
		labels   map[string]string
		want     string
	}{
		{
			name:   "both default labels without id labels",
			labels: map[string]string{"devcontainer.local_folder": workspace, "devcontainer.config_file": configFile},
			want:   bothDefaultLabelsID,
		},
		{
			name:   "the local folder label alone",
			labels: map[string]string{"devcontainer.local_folder": workspace},
			want:   localFolderOnlyID,
		},
		{
			name:     "only the id labels, an extra label changes nothing",
			idLabels: []string{"zeta=1", "app=agent"},
			labels:   map[string]string{"app": "agent", "zeta": "1", "devcontainer.local_folder": workspace, "extra": "x"},
			want:     customIDLabelsID,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := selector.New(workspace, tt.idLabels, "", "")
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if got := s.DevcontainerIDOf(tt.labels); got != tt.want {
				t.Errorf("DevcontainerIDOf(%v) = %q, want %q", tt.labels, got, tt.want)
			}
		})
	}
}

func TestParseIDLabel(t *testing.T) {
	tests := []struct {
		name      string
		entry     string
		wantName  string
		wantValue string
		wantErr   bool
	}{
		{name: "a name and a value", entry: "app=agent", wantName: "app", wantValue: "agent"},
		{name: "an equals sign in the value", entry: "k=a=b", wantName: "k", wantValue: "a=b"},
		{name: "an empty value", entry: "k=", wantName: "k", wantValue: ""},
		{name: "no equals sign", entry: "app", wantErr: true},
		{name: "an empty name", entry: "=agent", wantErr: true},
		{name: "a value that is not valid UTF-8", entry: "app=\xff", wantErr: true},
		{name: "a name that is not valid UTF-8", entry: "a\xffb=agent", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, value, err := selector.ParseIDLabel(tt.entry)
			if tt.wantErr {
				if err == nil {
					t.Errorf("ParseIDLabel(%q) = %q, %q, want an error", tt.entry, name, value)
				}
				return
			}
			if err != nil || name != tt.wantName || value != tt.wantValue {
				t.Errorf("ParseIDLabel(%q) = %q, %q, %v, want %q, %q, nil", tt.entry, name, value, err, tt.wantName, tt.wantValue)
			}
		})
	}
}

func TestCheckIDLabels(t *testing.T) {
	tests := []struct {
		name    string
		entries []string
		wantErr bool
	}{
		{name: "a list of distinct names", entries: []string{"app=agent", "tier=web"}},
		{name: "the same entry twice", entries: []string{"app=agent", "app=agent"}},
		{name: "an empty list"},
		{name: "two values for one name", entries: []string{"app=agent", "app=other"}, wantErr: true},
		{name: "an entry without an equals sign", entries: []string{"app"}, wantErr: true},
		{name: "an entry with an empty name", entries: []string{"=agent"}, wantErr: true},
		{name: "an entry that is not valid UTF-8", entries: []string{"app=\xff"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := selector.CheckIDLabels(tt.entries)
			if gotErr := err != nil; gotErr != tt.wantErr {
				t.Errorf("CheckIDLabels(%q) = %v, want an error: %v", tt.entries, err, tt.wantErr)
			}
		})
	}
}

func TestCheckDevcontainerID(t *testing.T) {
	tests := []struct {
		name    string
		id      string
		wantErr bool
	}{
		{name: "an id of the devcontainer tooling", id: bothDefaultLabelsID},
		{name: "one character short", id: bothDefaultLabelsID[1:], wantErr: true},
		{name: "one character long", id: bothDefaultLabelsID + "0", wantErr: true},
		{name: "an uppercase character", id: "1NES5920mmbiqp8b5fijl7tu4vaqscdt4a75v9cup3fsoks3nmn7", wantErr: true},
		{name: "a character past v", id: "1wes5920mmbiqp8b5fijl7tu4vaqscdt4a75v9cup3fsoks3nmn7", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := selector.CheckDevcontainerID(tt.id)
			if gotErr := err != nil; gotErr != tt.wantErr {
				t.Errorf("CheckDevcontainerID(%q) = %v, want an error: %v", tt.id, err, tt.wantErr)
			}
		})
	}
}

func TestSameConfigFile(t *testing.T) {
	realPath, linkedPath := symlinkedConfig(t)
	missing := filepath.Join(t.TempDir(), "missing.json")
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{name: "equal paths", a: configFile, b: configFile, want: true},
		{name: "a symlinked and a real path", a: linkedPath, b: realPath, want: true},
		{name: "a missing and an existing path", a: missing, b: realPath, want: false},
		{name: "two different missing paths", a: missing, b: missing + ".other", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := selector.SameConfigFile(tt.a, tt.b); got != tt.want {
				t.Errorf("SameConfigFile(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

// The expected ids come from `devcontainer read-configuration` of
// @devcontainers/cli 0.89.0 run with the labels as `--id-label`s.
func TestDevcontainerIDMatchesTheDevcontainerTooling(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{
			name:   "an older container with the local folder label only",
			labels: map[string]string{"devcontainer.local_folder": "/home/u/app"},
			want:   "0lmrsub9s2fk6f6ccnghbpj90et0ggel5j0q1i5n01q9t7fiimj8",
		},
		{
			name: "both default labels",
			labels: map[string]string{
				"devcontainer.local_folder": "/home/u/app",
				"devcontainer.config_file":  "/home/u/app/.devcontainer/devcontainer.json",
			},
			want: "1nes5920mmbiqp8b5fijl7tu4vaqscdt4a75v9cup3fsoks3nmn7",
		},
		{
			name: "another config of the same workspace",
			labels: map[string]string{
				"devcontainer.local_folder": "/home/u/app",
				"devcontainer.config_file":  "/home/u/app/.devcontainer/agent/devcontainer.json",
			},
			want: "0tc2kr4b6fnchrf7bvv0t2qann96jmvf5e5706q1253fagjsfn21",
		},
		{
			name:   "custom id labels given unsorted",
			labels: map[string]string{"zeta": "1", "app": "agent"},
			want:   "1l1vcbhnf2noeha0apk1v2a0gusts4jkqv0jn7jbj9cv560f8bj9",
		},
		{
			name:   "characters go's json escapes differently",
			labels: map[string]string{"devcontainer.local_folder": "/home/u/a b/ü<&>\"q"},
			want:   "06u69gd0856iobfpjfvabqgup6l8f1t3ml1g5j3e5j9qch0pango",
		},
		{
			name:   "an equals sign in a value",
			labels: map[string]string{"k": "a=b"},
			want:   "1enli4dsma2h7f1dphg3hslito5hihh3l768js509diq2ljjtieg",
		},
		{
			name:   "a line separator, a control character and a tab",
			labels: map[string]string{"k": "a\u2028b\x01c\td"},
			want:   "19mvnt0maloa4aans83en5tenbuovo6190catcciugatjhfn7kg3",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := selector.DevcontainerID(tt.labels); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}
