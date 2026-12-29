package engineget

// 固定している llama.cpp の版。版を上げる時は、GitHub のリリースAPIの
// size と digest をここへ写す:
//
//	gh api repos/ggml-org/llama.cpp/releases/tags/<tag> --jq '.assets[] | "\(.name) \(.size) \(.digest)"'
const (
	Tag     = "b13368" // 安定版 v1.2.0 が指すビルド
	baseURL = "https://github.com/ggml-org/llama.cpp/releases/download/"
)

// File は取得する1ファイル。
type File struct {
	Name   string
	Size   int64
	SHA256 string
}

var pins = map[Kind][]File{
	CUDA13: {
		{"llama-b13368-bin-win-cuda-13.5-x64.zip", 229711961, "587ec596e095bfdfa796197e47a8cd7116e580bf654d853f46fa5dd6e4efe70e"},
		{"cudart-llama-bin-win-cuda-13.5-x64.zip", 426314199, "c2bf4cc202bfbaaa7a0b75f5082457c3811326947bb216059b72839d844e9cba"},
	},
	CUDA12: {
		{"llama-b13368-bin-win-cuda-12.4-x64.zip", 389543210, "3295675782a69300436556f588fc56c3bd09200c6c9a259aca1114c0bcd56654"},
		{"cudart-llama-bin-win-cuda-12.4-x64.zip", 391443627, "8c79a9b226de4b3cacfd1f83d24f962d0773be79f1e7b75c6af4ded7e32ae1d6"},
	},
	Vulkan: {
		{"llama-b13368-bin-win-vulkan-x64.zip", 30696248, "77549767d85ad0fa04d8c5823394baad7b24ee032e2f444b065c65d51e125a07"},
	},
	CPU: {
		{"llama-b13368-bin-win-cpu-x64.zip", 27446602, "6ddc1b22f4d41c191097cb1474e6ccc64d76f006c2b178cb04c61e64cddc103f"},
	},
}
