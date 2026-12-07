package main

import (
	"strings"
	"testing"
)

// `show` output splits into each resource's block; indented comments inside
// a block don't start a new one.
func TestResourceBlocks(t *testing.T) {
	show := `# aws_sqs_queue.orders:
resource "aws_sqs_queue" "orders" {
    # (sensitive value)
    name = "orders"
}

# module.app.aws_iam_role.app[0]:
resource "aws_iam_role" "app" {
    name = "app"
}
`
	blocks := resourceBlocks(show)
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

func TestHCLString(t *testing.T) {
	for in, want := range map[string]string{
		"arn:aws:iam::000000000000:policy/read-assets": `"arn:aws:iam::000000000000:policy/read-assets"`,
		`a "quoted" \ id`: `"a \"quoted\" \\ id"`,
		"${var.x} %{if}":  `"$${var.x} %%{if}"`,
	} {
		if got := hclString(in); got != want {
			t.Errorf("hclString(%q) = %s, want %s", in, got, want)
		}
	}
}
