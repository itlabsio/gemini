package operator

import (
	"context"
	"log"
	"math/rand/v2"
	"time"

	"github.com/itlabsio/gemini/backend/internal/discovery"
)

// sizeRefreshInterval — период пересчёта размеров баз (pg_database_size).
const sizeRefreshInterval = 24 * time.Hour

// RunSizeRefresh (лидер) раз в сутки обновляет размеры уже известных баз всех
// инстансов. Список баз не меняет — новые/исчезнувшие видны только после
// ручного discovery.
func (o *Operator) RunSizeRefresh(ctx context.Context) {
	for {
		safely("refreshSizes", func() { o.refreshSizes(ctx) })
		select {
		case <-ctx.Done():
			return
		case <-time.After(sizeRefreshInterval + rand.N(templateReconcileJitter)):
		}
	}
}

func (o *Operator) refreshSizes(ctx context.Context) {
	insts, err := o.store.ListInstances(ctx, "")
	if err != nil {
		log.Printf("operator: size refresh: list instances: %v", err)
		return
	}
	for _, inst := range insts {
		if ctx.Err() != nil {
			return
		}
		user, pass, err := o.resolveCreds(ctx, inst.ID)
		if err != nil {
			log.Printf("operator: size refresh: %s: creds: %v", inst.Name, err)
			continue
		}
		res, err := discovery.ListDatabases(ctx, discovery.Target{
			Host: inst.Host, Port: inst.Port, SSLMode: inst.SSLMode,
			RootCertPEM: inst.SSLRootCert, AdminDB: inst.DiscoveryDB,
			User: user, Password: pass,
		})
		if err != nil {
			log.Printf("operator: size refresh: %s: %v", inst.Name, err)
			continue
		}
		if err := o.store.UpdateSizes(ctx, inst.ID, res.Sizes); err != nil {
			log.Printf("operator: size refresh: %s: store: %v", inst.Name, err)
		}
	}
}
