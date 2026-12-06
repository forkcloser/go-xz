module github.com/forkcloser/go-xz/v2/internal/upstreamdiff

go 1.26.0

require (
	// The version decides nothing: `just test-upstreamdiff` builds this
	// module in a workspace with the tree it sits in.
	github.com/forkcloser/go-xz/v2 v2.0.0-rc.4
	github.com/ulikunitz/xz v0.5.17
)
