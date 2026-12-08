module golang.ngrok.com/muxado/benchmarks

go 1.26.0

replace golang.ngrok.com/muxado/v2 => ../

require (
	github.com/hashicorp/yamux v0.1.2
	golang.ngrok.com/muxado/v2 v2.0.0
	golang.org/x/crypto v0.60.0
)

require golang.org/x/sys v0.50.0 // indirect
