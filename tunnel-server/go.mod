module github.com/example/contactsync/tunnel-server

go 1.25.0

require cep/argon4 v0.0.0

require (
	github.com/cloudflare/circl v1.6.5 // indirect
	github.com/flynn/noise v1.1.0 // indirect
	golang.org/x/crypto v0.54.0 // indirect
	golang.org/x/sys v0.47.0 // indirect
)

replace cep/argon4 => ../cep/argon4
