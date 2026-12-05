package engine

import "testing"

func TestFindSumFormats(t *testing.T) {
	const h = "cba84b26e0df5ae7f74fc66b86a95b866872a86292ebd84fa1e959927edd93bf"
	cases := []struct{ text, file, want string }{
		// sha256sum, as on Linux and macOS (and yt-dlp's SHA2-256SUMS)
		{h + "  deno-x86_64-unknown-linux-gnu.zip\n", "deno-x86_64-unknown-linux-gnu.zip", h},
		{"0000000000000000000000000000000000000000000000000000000000000000  other.zip\n" + h + " *yt-dlp.exe\n", "yt-dlp.exe", h},
		// Deno's Windows file: PowerShell's Get-FileHash | Format-List, CRLF, upper case
		{"\r\nAlgorithm : SHA256\r\nHash      : CBA84B26E0DF5AE7F74FC66B86A95B866872A86292EBD84FA1E959927EDD93BF\r\nPath      : C:\\a\\deno\\deno\\target\\release\\deno-x86_64-pc-windows-msvc.zip\r\n\r\n", "deno-x86_64-pc-windows-msvc.zip", h},
		// …but not when it names a different file
		{"Algorithm : SHA256\r\nHash      : " + h + "\r\nPath      : C:\\x\\something-else.zip\r\n", "deno-x86_64-pc-windows-msvc.zip", ""},
		// a file holding only the hash
		{h + "\n", "ffmpeg.zip", h},
		{"not a checksum\n", "x.zip", ""},
	}
	for i, c := range cases {
		if got := findSum(c.text, c.file); got != c.want {
			t.Errorf("case %d: got %q, want %q", i, got, c.want)
		}
	}
}

func TestFindSumOddLines(t *testing.T) {
	for _, text := range []string{":\n", " : \n", "::::\n", "Hash :\n", "Path : \n"} {
		_ = findSum(text, "x.zip") // must not panic
	}
}
