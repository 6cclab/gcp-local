package iactest

import (
	"strings"
	"testing"
)

// `show` output splits into each resource's block; indented comments inside
// a block don't start a new one, and a notice before the first is dropped.
func TestResourceBlocks(t *testing.T) {
	show := `gcp-local: provider "google" sends 3 of 9 Google APIs to local services.
# aws_sqs_queue.orders:
resource "aws_sqs_queue" "orders" {
    # (sensitive value)
    name = "orders"
}

# module.app.aws_iam_role.app[0]:
resource "aws_iam_role" "app" {
    name = "app"
}
`
	blocks := ResourceBlocks(show)
	if len(blocks) != 2 {
		t.Fatalf("got %d blocks: %q", len(blocks), blocks)
	}
	if b := blocks["aws_sqs_queue.orders"]; !strings.Contains(b, `name = "orders"`) || !strings.Contains(b, "(sensitive value)") || strings.Contains(b, `"app"`) {
		t.Errorf("orders block: %q", b)
	}
	if b := blocks["module.app.aws_iam_role.app[0]"]; !strings.Contains(b, `name = "app"`) {
		t.Errorf("role block: %q", b)
	}
}

func TestImportBlocks(t *testing.T) {
	got := ImportBlocks([]Import{{"aws_iam_role.app", "app"}, {"google_folder.x", `a "q" ${v}`}})
	want := "import {\n  to = aws_iam_role.app\n  id = \"app\"\n}\nimport {\n  to = google_folder.x\n  id = \"a \\\"q\\\" $${v}\"\n}\n"
	if got != want {
		t.Errorf("ImportBlocks:\n%s\nwant\n%s", got, want)
	}
}

func TestHCLString(t *testing.T) {
	for in, want := range map[string]string{
		"arn:aws:iam::000000000000:policy/read-assets": `"arn:aws:iam::000000000000:policy/read-assets"`,
		`a "quoted" \ id`: `"a \"quoted\" \\ id"`,
		"${var.x} %{if}":  `"$${var.x} %%{if}"`,
	} {
		if got := HCLString(in); got != want {
			t.Errorf("HCLString(%q) = %s, want %s", in, got, want)
		}
	}
}

// Outputs skips a wrapper's notice before the JSON and stringifies values.
func TestOutputs(t *testing.T) {
	out := "gcp-local: provider \"google\" sends 3 of 9 Google APIs to local services.\n" +
		`{"folder_id":{"sensitive":false,"type":"string","value":"folders/123"},"count":{"value":2}}` + "\n"
	got, err := Outputs(out)
	if err != nil || got["folder_id"] != "folders/123" || got["count"] != "2" {
		t.Fatalf("Outputs = %v, %v", got, err)
	}
	if _, err := Outputs("no json here"); err == nil {
		t.Error("Outputs without JSON: want an error")
	}
}
