/*
Copyright The Platform Mesh Authors.
SPDX-License-Identifier: Apache-2.0
*/

package cmd

import (
	"context"
	"net/http"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/spf13/cobra"

	"github.com/platform-mesh/contrib-eventing/internal/config"
	"github.com/platform-mesh/contrib-eventing/internal/publish"
	"github.com/platform-mesh/contrib-eventing/internal/sci"
	"github.com/platform-mesh/contrib-eventing/internal/sources/openfga"
	sciadapter "github.com/platform-mesh/contrib-eventing/internal/sources/sci"
	pmcontext "go.platform-mesh.io/golang-commons/context"

	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

var sciAdapterCfg = config.NewSCIAdapterConfig()

var sciAdapterCmd = &cobra.Command{
	Use:   "sci-adapter",
	Short: "publish logins of SAP Cloud Identity Services from the SAP BTP audit log",
	Run:   runSCIAdapter,
}

func init() {
	sciAdapterCfg.AddFlags(sciAdapterCmd.Flags())
}

func runSCIAdapter(_ *cobra.Command, _ []string) { // coverage-ignore
	cfg := sciAdapterCfg
	if cfg.Namespace == "" {
		log.Fatal().Msg("POD_NAMESPACE or --namespace must be set")
	}
	if cfg.SCI.URL == "" {
		log.Fatal().Msg("--sci-url must be set")
	}
	if cfg.MaxWindow <= 0 || cfg.Overlap < 0 {
		log.Fatal().Msg("--max-window must be positive and --overlap not negative")
	}
	auditLog, err := sci.NewAuditLog(cfg.AuditLogKeyFile)
	if err != nil {
		log.Fatal().Err(err).Msg("unable to read the audit log service key")
	}
	ctrl.SetLogger(log.ComponentLogger("controller-runtime").Logr())
	ctx, _, shutdown := pmcontext.StartContext(log, cfg, defaultCfg.ShutdownTimeout)
	defer shutdown()
	scim, attr := sciDirectory(ctx, cfg.SCI, cfg.UserClaim)

	restCfg, err := rest.InClusterConfig()
	if err != nil {
		log.Fatal().Err(err).Msg("unable to load in-cluster config")
	}
	kube, err := ctrlruntimeclient.New(restCfg, ctrlruntimeclient.Options{Scheme: clientgoscheme.Scheme})
	if err != nil {
		log.Fatal().Err(err).Msg("unable to create client")
	}

	httpClient := &http.Client{Timeout: 10 * time.Second}
	pub := &publish.Publisher{Client: httpClient, TokenFile: cfg.TokenFile}
	a := &sciadapter.Adapter{
		AuditLog:      auditLog,
		Category:      cfg.AuditLogCategory,
		Users:         scim,
		UserAttribute: attr,
		FGA:           &openfga.Client{BaseURL: cfg.OpenFGAURL, HTTP: httpClient},
		SkipStores:    cfg.SkipStores,
		Kube:          kube,
		Namespace:     cfg.Namespace,
		Interval:      cfg.Interval,
		Overlap:       cfg.Overlap,
		MaxWindow:     cfg.MaxWindow,
		Log:           log,
		Publish: func(ctx context.Context, e cloudevents.Event) error {
			return pub.Publish(ctx, cfg.IngressURL, e)
		},
	}
	log.Info().Str("sci", cfg.SCI.URL).Str("userAttribute", attr).Dur("overlap", cfg.Overlap).Msg("starting adapter")
	if err := a.Run(ctx); err != nil {
		log.Fatal().Err(err).Msg("adapter stopped")
	}
}
