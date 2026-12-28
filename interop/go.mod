module golang.ngrok.com/muxado/v2/interop

go 1.26.0

require (
	example.com/muxadoold v0.0.0
	golang.ngrok.com/muxado/v2 v2.0.0
)

// the version under test: the working tree
replace golang.ngrok.com/muxado/v2 => ../

// the version to interoperate with: put in place by run.sh
replace example.com/muxadoold => ./old
