// Command velora7_snapshot waits for the Beijing closing bell, then records
// only the immutable friend and broadcast scores alongside the private roster.
package main

import (
	"context"
	"log"

	"eigenflux_server/api/consolev2"
	"eigenflux_server/pkg/config"
	"eigenflux_server/pkg/db"
)

func main() {
	cfg := config.Load()
	db.Init(cfg.PgDSN)
	if err := consolev2.FreezeVeloraMetrics(context.Background(), db.DB, cfg); err != nil {
		log.Fatal(err)
	}
	log.Print("Velora7 closing snapshot saved")
}
