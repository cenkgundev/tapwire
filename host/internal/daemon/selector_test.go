package daemon

import "testing"

func TestParseTreeAndFindNode(t *testing.T) {
	raw := []byte(`{
		"seq": 12,
		"ts": 1700000000000,
		"pkg": "com.android.settings",
		"nodes": [
			{"id":"title","cls":"TextView","t":"Network & internet","d":"","b":[0,100,500,180],"cx":250,"cy":140,"c":false,"e":false,"s":false,"v":true},
			{"id":"wifi_btn","cls":"LinearLayout","t":"Wi-Fi","d":"Connect to Wi-Fi","b":[0,200,500,300],"cx":250,"cy":250,"c":true,"e":false,"s":false,"v":true},
			{"id":"wifi_hidden","cls":"TextView","t":"Wi-Fi","d":"","b":[0,0,0,0],"cx":0,"cy":0,"c":false,"e":false,"s":false,"v":false},
			{"id":"search_bar","cls":"EditText","t":"","d":"Search settings","b":[20,40,980,100],"cx":500,"cy":70,"c":true,"e":true,"s":false,"v":true}
		]
	}`)

	tree, err := ParseTree(raw)
	if err != nil {
		t.Fatalf("ParseTree failed: %v", err)
	}
	if tree.Seq != 12 || tree.Pkg != "com.android.settings" || len(tree.Nodes) != 4 {
		t.Fatalf("unexpected tree header: %+v", tree)
	}

	// Exact text match prefers visible + clickable over hidden non-clickable.
	n, ok := FindNode(tree, "wi-fi")
	if !ok || n.ID != "wifi_btn" || n.CX != 250 || n.CY != 250 {
		t.Fatalf("expected wifi_btn, got (%+v, %v)", n, ok)
	}

	// Visible substring match must beat an invisible exact match.
	visTree := &Tree{
		Nodes: []Node{
			{ID: "hidden_exact", Text: "Settings", Visible: false, Clickable: false},
			{ID: "visible_sub", Text: "Settings Menu", Visible: true, Clickable: true, CX: 100, CY: 200},
		},
	}
	n, ok = FindNode(visTree, "Settings")
	if !ok || n.ID != "visible_sub" {
		t.Fatalf("expected visible_sub to beat hidden_exact, got (%+v, %v)", n, ok)
	}

	// Substring match on text (case-insensitive).
	n, ok = FindNode(tree, "INTERNET")
	if !ok || n.ID != "title" {
		t.Fatalf("expected title, got (%+v, %v)", n, ok)
	}

	// Content description match.
	n, ok = FindNode(tree, "search settings")
	if !ok || n.ID != "search_bar" || !n.Editable {
		t.Fatalf("expected search_bar, got (%+v, %v)", n, ok)
	}

	// ID selector match with '#'.
	n, ok = FindNode(tree, "#search_bar")
	if !ok || n.ID != "search_bar" {
		t.Fatalf("expected search_bar by #id, got (%+v, %v)", n, ok)
	}

	// ID substring match.
	n, ok = FindNode(tree, "#wifi")
	if !ok || n.ID != "wifi_btn" {
		t.Fatalf("expected wifi_btn by #wifi, got (%+v, %v)", n, ok)
	}

	// Non-existent query returns false.
	if _, ok := FindNode(tree, "does-not-exist"); ok {
		t.Fatal("expected no match for missing query")
	}

	// Empty/nil guards.
	if _, ok := FindNode(nil, "Wi-Fi"); ok {
		t.Fatal("expected false on nil tree")
	}
	if _, ok := FindNode(tree, "   "); ok {
		t.Fatal("expected false on blank query")
	}
}

func TestSanitizeSerial(t *testing.T) {
	if got := SanitizeSerial("192.168.1.50:5555"); got != "192_168_1_50_5555" {
		t.Fatalf("unexpected sanitized serial: %q", got)
	}
	if got := SocketPath("emulator-5554"); got != "/tmp/tapwire-emulator-5554.sock" {
		t.Fatalf("unexpected socket path: %q", got)
	}
}
