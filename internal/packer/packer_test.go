package packer

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

func TestBuildTorrent_OfficialSpecVector(t *testing.T) {
	// Verify against the exact Bencode prefix vector in PROTOCOL_SPECIFICATION.md Section 4:
	// d10:created by19:NodeStone Packer v213:creation datei1795264834e4:infod9:file treed22:piston-meta.mojang.comd2:v1d8:packagesd40:17c54eb33b5d4a8f9c04eb1234567890abcdef01d11:1.21.4.jsond0:d6:lengthi28540e11:pieces root32:<32-byte-merkle-root>eeeeeee12:meta versioni2e4:name19:minecraft-1.21-full10:ns-mirrorsd23:libraries.minecraft.netl37:https://bmclapi2.bangbang93.com/mavene22:piston-data.mojang.coml31:https://bmclapi2.bangbang93.come22:piston-meta.mojang.coml31:https://bmclapi2.bangbang93.come32:resources.download.minecraft.netl38:https://bmclapi2.bangbang93.com/assetsee10:ns-schemesl8:https://e12:piece lengthi16384ee12:piece layersdee
	dummyRoot := bytes.Repeat([]byte{0xaa}, 32)
	dummyLayer := bytes.Repeat([]byte{0xbb}, 64)

	opts := TorrentOptions{
		Name:         "minecraft-1.21-full",
		PieceLength:  16384,
		CreatedBy:    "NodeStone Packer v2",
		CreationDate: 1795264834,
		NSSchemes:    []string{"https://"},
		NSMirrors: map[string][]string{
			"libraries.minecraft.net":          {"https://bmclapi2.bangbang93.com/maven"},
			"piston-data.mojang.com":           {"https://bmclapi2.bangbang93.com"},
			"piston-meta.mojang.com":           {"https://bmclapi2.bangbang93.com"},
			"resources.download.minecraft.net": {"https://bmclapi2.bangbang93.com/assets"},
		},
		Files: []FileEntry{
			{
				Segments: []string{"piston-meta.mojang.com", "v1", "packages", "17c54eb33b5d4a8f9c04eb1234567890abcdef01", "1.21.4.json"},
				Merkle: FileMerkleResult{
					Length:      28540,
					PiecesRoot:  dummyRoot,
					PieceLayers: dummyLayer,
				},
			},
		},
	}

	bt, err := BuildTorrent(opts)
	if err != nil {
		t.Fatalf("BuildTorrent failed: %v", err)
	}

	if len(bt.InfoHashV2) != 64 {
		t.Errorf("expected 64-char hex InfoHashV2, got %q", bt.InfoHashV2)
	}

	// Verify the first 219 bytes match the official specification Base64 prefix vector!
	wantPrefixB64 := "ZDEwOmNyZWF0ZWQgYnkxOTpOb2RlU3RvbmUgUGFja2VyIHYyMTM6Y3JlYXRpb24gZGF0ZWkxNzk1MjY0ODM0ZTQ6aW5mb2Q5OmZpbGUgdHJlZWQyMjpwaXN0b24tbWV0YS5tb2phbmcuY29tZDI6djFkODpwYWNrYWdlc2Q0MDoxN2M1NGViMzNiNWQ0YThmOWMwNGViMTIzNDU2Nzg5MGFiY2RlZjAxZDExOjEuMjEuNC5qc29uZDA6ZDY6bGVuZ3RoaTI4NTQwZTExOnBpZWNlcyByb290MzI6"
	gotPrefixB64 := base64.StdEncoding.EncodeToString(bt.TorrentBytes[:219])
	if gotPrefixB64 != wantPrefixB64 {
		t.Errorf("Bencode prefix mismatch:\ngot:  %s\nwant: %s", gotPrefixB64, wantPrefixB64)
	}

	// Also verify multi-block file merkling
	content := bytes.Repeat([]byte("NodeStoneCompassProtocol"), 2000) // 48,000 bytes (> 16384)
	res, err := ComputeFileMerkle(bytes.NewReader(content), 16384)
	if err != nil {
		t.Fatalf("ComputeFileMerkle failed: %v", err)
	}
	if res.Length != 48000 {
		t.Errorf("Length = %d, want 48000", res.Length)
	}
	if len(res.PiecesRoot) != 32 {
		t.Errorf("len(PiecesRoot) = %d, want 32", len(res.PiecesRoot))
	}
	if len(res.PieceLayers) != 3*32 {
		t.Errorf("len(PieceLayers) = %d, want %d (3 pieces * 32B)", len(res.PieceLayers), 3*32)
	}

	// Verify configurable larger piece length (e.g., 65536 where 48,000 bytes fits in 1 piece)
	resLarge, err := ComputeFileMerkle(bytes.NewReader(content), 65536)
	if err != nil {
		t.Fatalf("ComputeFileMerkle(65536) failed: %v", err)
	}
	if len(resLarge.PieceLayers) != 0 {
		t.Errorf("expected empty PieceLayers when file <= pieceLength, got %d bytes", len(resLarge.PieceLayers))
	}
	if !bytes.Equal(res.PiecesRoot, resLarge.PiecesRoot) {
		t.Errorf("PiecesRoot should be identical regardless of pieceLength for the same file content!")
	}
	_ = strings.ToLower(bt.InfoHashV2)
}
