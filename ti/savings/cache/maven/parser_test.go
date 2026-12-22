package maven

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sirupsen/logrus"
)

func TestReportPathPattern(t *testing.T) {
	tests := []struct {
		name      string
		workspace string
		want      string
	}{
		{
			name:      "Linux workspace",
			workspace: "/harness/workspace",
			want:      "/harness/workspace/**/target/maven-incremental/*.xml",
		},
		{
			name:      "Windows workspace",
			workspace: `C:\harness\workspace`,
			want:      "C:/harness/workspace/**/target/maven-incremental/*.xml",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := reportPathPattern(tt.workspace); got != tt.want {
				t.Fatalf("reportPathPattern(%q) = %q, want %q", tt.workspace, got, tt.want)
			}
		})
	}
}

func TestParseSavingsCreatesMarkerInTempDir(t *testing.T) {
	tempDir := t.TempDir()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, tempDir)
	}

	workspace := t.TempDir()
	reportPath := filepath.Join(workspace, "module", "target", "maven-incremental", "report.xml")
	if err := os.MkdirAll(filepath.Dir(reportPath), 0o755); err != nil {
		t.Fatal(err)
	}
	report := `<cacheReport><projects><project><groupId>com.example</groupId><artifactId>demo</artifactId><checksumMatched>true</checksumMatched><lifecycleMatched>true</lifecycleMatched><source>REMOTE</source></project></projects></cacheReport>`
	if err := os.WriteFile(reportPath, []byte(report), 0o600); err != nil {
		t.Fatal(err)
	}

	_, reports, err := ParseSavings(workspace, logrus.New())
	if err != nil {
		t.Fatalf("ParseSavings error: %v", err)
	}
	if len(reports) != 1 {
		t.Fatalf("got %d reports, want 1", len(reports))
	}

	markerPath := markerFilePath(markerDirPath(), reportPath)
	wantMarkerDir := filepath.Join(tempDir, "maven-cache-marker")
	if got := filepath.Dir(markerPath); got != wantMarkerDir {
		t.Fatalf("marker directory = %q, want %q", got, wantMarkerDir)
	}
	content, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatalf("read marker file: %v", err)
	}
	if string(content) != reportPath {
		t.Fatalf("marker content = %q, want %q", content, reportPath)
	}
}
