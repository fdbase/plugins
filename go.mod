module github.com/realchendahuang/fdbase/plugins

go 1.26.0

require (
	github.com/coder/websocket v1.8.16
	github.com/jackc/pgx/v5 v5.7.6
	github.com/realchendahuang/fdbase/server v0.0.0
)

require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/crypto v0.61.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/text v0.45.0 // indirect
)

replace github.com/realchendahuang/fdbase/server => ../server
