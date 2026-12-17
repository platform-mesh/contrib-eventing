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
	"github.com/platform-mesh/contrib-eventing/internal/keycloak"
	"github.com/platform-mesh/contrib-eventing/internal/publish"
	"github.com/platform-mesh/contrib-eventing/internal/sci"
	"github.com/platform-mesh/contrib-eventing/internal/sources/openfga"
	pmcontext "go.platform-mesh.io/golang-commons/context"

	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlruntimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

var openFGAAdapterCfg = config.NewOpenFGAAdapterConfig()

var openFGAAdapterCmd = &cobra.Command{
	Use:   "openfga-adapter",
	Short: "publish membership changes from the OpenFGA changelog",
	Run:   runOpenFGAAdapter,
}

func init() {
	openFGAAdapterCfg.AddFlags(openFGAAdapterCmd.Flags())
}

func runOpenFGAAdapter(_ *cobra.Command, _ []string) { // coverage-ignore
	cfg := openFGAAdapterCfg
	if cfg.Namespace == "" {
		log.Fatal().Msg("POD_NAMESPACE or --namespace must be set")
	}
	// Needed without Keycloak, too: under email the member's email is the id.
	if cfg.UserClaim != "email" && cfg.UserClaim != "sub" {
		log.Fatal().Str("userClaim", cfg.UserClaim).Msg("--user-claim must be email or sub")
	}
	ctrl.SetLogger(log.ComponentLogger("controller-runtime").Logr())
	ctx, _, shutdown := pmcontext.StartContext(log, cfg, defaultCfg.ShutdownTimeout)
	defer shutdown()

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
	a := &openfga.Adapter{
		FGA:        &openfga.Client{BaseURL: cfg.OpenFGAURL, HTTP: httpClient},
		SkipStores: cfg.SkipStores,
		UserClaim:  cfg.UserClaim,
		Kube:       kube,
		Namespace:  cfg.Namespace,
		Interval:   cfg.Interval,
		Log:        log,
		Publish: func(ctx context.Context, e cloudevents.Event) error {
			return pub.Publish(ctx, cfg.IngressURL, e)
		},
	}
	if cfg.SCI.URL != "" {
		if _, _, err := config.ReadCredentials(cfg.ClientIDFile, cfg.ClientSecretFile); err == nil {
			log.Fatal().Msg("names come from Keycloak or from SAP Cloud Identity Services, not both: remove the Keycloak reader's Secret or unset --sci-url")
		}
		scim, attr := sciDirectory(ctx, cfg.SCI, cfg.UserClaim)
		a.Profiles = openfga.NewSCIProfiles(scim, attr, cfg.NameTTL)
	} else if kc := keycloakClient(ctx, cfg.KeycloakConfig); kc != nil {
		a.Profiles = &openfga.KeycloakProfiles{Users: &keycloak.Users{Client: kc, TTL: cfg.NameTTL}, UserClaim: cfg.UserClaim}
		a.Logins = &openfga.KeycloakLogins{KC: kc, UserClaim: cfg.UserClaim}
	}
	if cfg.CoreKubeconfig != "" {
		coreCfg, err := clientcmd.BuildConfigFromFlags("", cfg.CoreKubeconfig)
		if err != nil {
			log.Fatal().Err(err).Msg("unable to load core kubeconfig")
		}
		a.Paths = &openfga.AccountPaths{Config: coreCfg, EndpointSlice: cfg.CoreEndpointSlice, Grace: time.Minute, SyncTimeout: 5 * time.Minute, Log: log}
		if err := a.Paths.Start(ctx); err != nil {
			log.Fatal().Err(err).Msg("unable to watch account paths")
		}
	}
	log.Info().Str("openfga", cfg.OpenFGAURL).Bool("accountPaths", a.Paths != nil).Str("userClaim", a.UserClaim).Bool("keycloak", a.Logins != nil).Str("sci", cfg.SCI.URL).Msg("starting adapter")
	if err := a.Run(ctx); err != nil {
		log.Fatal().Err(err).Msg("adapter stopped")
	}
}

// keycloakClient connects to Keycloak if the reader's secret is there. If not,
// snapshots have no names and none follow logins, which is what an install
// without Keycloak access gets.
func keycloakClient(ctx context.Context, cfg config.KeycloakConfig) *keycloak.Client { // coverage-ignore
	clientID, secret, err := config.ReadCredentials(cfg.ClientIDFile, cfg.ClientSecretFile)
	if err != nil {
		log.Info().Err(err).Msg("no Keycloak access, member snapshots have no names")
		return nil
	}
	return keycloak.NewClient(ctx, cfg.URL, clientID, secret)
}

// sciDirectory connects to the user directory of SAP Cloud Identity Services
// and returns the IAS attribute that is the platform's user id. Anything
// missing is fatal: the operator asked for it with --sci-url.
func sciDirectory(ctx context.Context, cfg config.SCIConfig, claim string) (*sci.SCIM, string) { // coverage-ignore
	attr, err := sci.UserAttribute(claim, cfg.SubjectAttribute)
	if err != nil {
		log.Fatal().Err(err).Msg("unable to map users of SAP Cloud Identity Services")
	}
	clientID, secret, err := config.ReadCredentials(cfg.ClientIDFile, cfg.ClientSecretFile)
	if err != nil {
		log.Fatal().Err(err).Msg("unable to read the SAP Cloud Identity Services client credentials")
	}
	return sci.NewSCIM(ctx, cfg.URL, clientID, secret), attr
}
