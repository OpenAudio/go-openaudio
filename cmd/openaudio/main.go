package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/grpcreflect"
	"github.com/OpenAudio/go-openaudio/pkg/common"
	"github.com/OpenAudio/go-openaudio/pkg/core"
	"github.com/OpenAudio/go-openaudio/pkg/core/config"
	coreServer "github.com/OpenAudio/go-openaudio/pkg/core/server"
	oaenv "github.com/OpenAudio/go-openaudio/pkg/env"
	"github.com/OpenAudio/go-openaudio/pkg/eth"
	"github.com/OpenAudio/go-openaudio/pkg/etl"
	"github.com/OpenAudio/go-openaudio/pkg/etlserver"
	"github.com/OpenAudio/go-openaudio/pkg/explorer"
	"github.com/OpenAudio/go-openaudio/pkg/lifecycle"
	"github.com/OpenAudio/go-openaudio/pkg/location"
	aLogger "github.com/OpenAudio/go-openaudio/pkg/logger"
	"github.com/OpenAudio/go-openaudio/pkg/mcp"
	"github.com/OpenAudio/go-openaudio/pkg/mediorum"
	"github.com/OpenAudio/go-openaudio/pkg/mediorum/server"
	"github.com/OpenAudio/go-openaudio/pkg/mediorum/server/signature"
	"github.com/OpenAudio/go-openaudio/pkg/mirror"
	"github.com/OpenAudio/go-openaudio/pkg/pos"
	"github.com/OpenAudio/go-openaudio/pkg/system"
	"github.com/OpenAudio/go-openaudio/pkg/uptime"
	"github.com/OpenAudio/go-openaudio/pkg/version"
	"github.com/gowebpki/jcs"
	"go.akshayshah.org/connectproto"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	v1 "github.com/OpenAudio/go-openaudio/pkg/api/core/v1"
	corev1connect "github.com/OpenAudio/go-openaudio/pkg/api/core/v1/v1connect"
	ethv1connect "github.com/OpenAudio/go-openaudio/pkg/api/eth/v1/v1connect"
	etlv1connect "github.com/OpenAudio/go-openaudio/pkg/api/etl/v1/v1connect"
	storagev1connect "github.com/OpenAudio/go-openaudio/pkg/api/storage/v1/v1connect"
	systemv1connect "github.com/OpenAudio/go-openaudio/pkg/api/system/v1/v1connect"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"golang.org/x/crypto/acme/autocert"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"golang.org/x/sync/errgroup"
)

const (
	// defaultHTTPPort is shared by the echo server and by the URL the embedded
	// ETL uses to reach it. They must agree.
	defaultHTTPPort = "80"

	initialBackoff = 10 * time.Second
	maxBackoff     = 10 * time.Minute
	maxRetries     = 10
)

var startTime time.Time

// Common global options
var (
	marshalOpts   = protojson.MarshalOptions{EmitUnpopulated: true}
	unmarshalOpts = protojson.UnmarshalOptions{DiscardUnknown: true}

	// Compose them into the Connect handler option
	connectJSONOpt = connectproto.WithJSON(marshalOpts, unmarshalOpts)
)

type proxyConfig struct {
	path   string
	target string
}

type serverConfig struct {
	httpPort   string
	httpsPort  string
	hostname   string
	tlsEnabled bool
}

func main() {
	// Subcommands run instead of the node, in their own container. See
	// entrypoint.sh, which dispatches them before any node setup.
	if len(os.Args) > 1 && os.Args[1] == "mirror" {
		os.Exit(mirror.Main(os.Args[2:]))
	}

	startTime = time.Now().UTC()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hostUrl := setupHostUrl()
	posChannel := make(chan pos.PoSRequest)
	dbUrl := config.GetDbURL()

	rootLogger, err := aLogger.CreateLogger(config.GetRuntimeEnvironment(), config.GetLogLevel())
	if err != nil {
		panic(fmt.Sprintf("failed to create root zap logger: %v", err))
	}
	rootLogger = rootLogger.With(zap.String("node", hostUrl.String()))
	defer rootLogger.Sync() // flush logs before shutdown
	rootLifecycle := lifecycle.NewLifecycle(ctx, "root lifecycle", rootLogger)

	setupDelegateKeyPair(rootLogger)

	// Read config to check feature flags
	cfg, err := config.ReadConfig()
	if err != nil {
		panic(fmt.Sprintf("failed to read config: %v", err))
	}

	ethService := eth.NewEthService(dbUrl, config.GetEthRPC(), config.GetRegistryAddress(), rootLogger, config.GetRuntimeEnvironment())
	coreService := coreServer.NewCoreService()
	storageService := server.NewStorageService()
	// Only set storage service on core if storage is enabled
	if isStorageEnabled() {
		coreService.SetStorageService(storageService)
	}

	// Initialize ETL service if enabled
	var etlService *etlserver.ETLService
	if cfg.EnableETL {
		httpClient := &http.Client{Timeout: 30 * time.Second}
		coreClient := corev1connect.NewCoreServiceClient(httpClient, etlCoreBaseURL(), connectJSONOpt)
		indexer := etl.New(coreClient, rootLogger)
		indexer.SetDBURL(dbUrl)
		indexer.SetCheckReadiness(false) // Don't wait for core to be ready when console is enabled

		// Configure ETL data types and background jobs from env vars
		etlConfig := etl.DefaultConfig()
		etlConfig.ReadDataTypesEnv()
		etlConfig.ReadBackgroundJobsEnv()
		indexer.SetConfig(etlConfig)

		locationDB, err := location.NewLocationService()
		if err != nil {
			rootLogger.Error("error creating location service", zap.Error(err))
			panic(fmt.Sprintf("failed to create location service: %v", err))
		}
		etlService = etlserver.NewETLService(indexer, locationDB, rootLogger)
	}

	systemService := system.NewSystemService(coreService, storageService)
	mcpConfig := mcp.ConfigFromEnv(hostUrl)

	services := []struct {
		name    string
		fn      func() error
		enabled bool
	}{
		{
			"audiusd-echo-server",
			func() error {
				return startEchoProxy(hostUrl, rootLogger, coreService, storageService, systemService, ethService, etlService, cfg, mcpConfig)
			},
			true,
		},
		{
			"core",
			func() error { return core.Run(ctx, rootLifecycle, rootLogger, posChannel, coreService, ethService) },
			true,
		},
		{
			"mediorum",
			func() error {
				return mediorum.Run(rootLifecycle, rootLogger, posChannel, storageService, coreService, ethService)
			},
			isStorageEnabled(),
		},
		{
			"uptime",
			func() error { return uptime.Run(ctx, ethService) },
			isUpTimeEnabled(hostUrl),
		},
		{
			"eth",
			func() error { return ethService.Run(ctx) },
			true,
		},
		{
			"etl",
			func() error {
				if etlService == nil {
					return nil
				}
				etlService.SetRunDownMigrations(oaenv.Bool("OPENAUDIO_ETL_RUN_DOWN_MIGRATIONS"))
				return etlService.Run()
			},
			cfg.EnableETL,
		},
		{
			"mcp",
			func() error { return mcp.Run(ctx, mcpConfig, rootLogger) },
			mcpConfig.Enabled,
		},
	}

	for _, svc := range services {
		if svc.enabled {
			runWithRecover(svc.name, ctx, rootLogger, svc.fn)
		}
	}

	// Wait for shutdown signal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan

	rootLogger.Info("Received termination signal, shutting down...")
	cancel()
	<-ctx.Done()
	rootLogger.Info("Shutdown complete!")
}

func runWithRecover(name string, ctx context.Context, logger *zap.Logger, f func() error) {
	backoff := initialBackoff
	retries := 0

	var run func()
	run = func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("goroutine panicked", zap.String("name", name), zap.Any("error", r))
				logger.Error("stack trace", zap.String("name", name), zap.String("stack trace", string(debug.Stack())))

				select {
				case <-ctx.Done():
					logger.Info("shutdown requested, not restarting", zap.String("name", name))
					return
				default:
					if retries >= maxRetries {
						logger.Error(fmt.Sprintf("exceeded maximum retry attempts (%d). Not restarting.", maxRetries), zap.String("name", name))
						return
					}

					retries++
					logger.Info(fmt.Sprintf("service will restart in %v (attempt %d/%d)", backoff, retries, maxRetries), zap.String("name", name))
					time.Sleep(backoff)

					// Exponential backoff
					backoff = time.Duration(float64(backoff) * 2)
					if backoff > maxBackoff {
						backoff = maxBackoff
					}

					// Restart the goroutine
					go run()
				}
			}
		}()

		if err := f(); err != nil {
			logger.Error("error running service", zap.String("name", name), zap.Error(err))
			// Treat errors like panics and restart the service
			panic(fmt.Sprintf("%s error: %v", name, err))
		}
	}

	go run()
}

func setupHostUrl() *url.URL {
	if u, err := url.Parse(oaenv.String("OPENAUDIO_NODE_ENDPOINT", "nodeEndpoint")); err != nil {
		return &url.URL{Scheme: "http", Host: "localhost"}
	} else {
		return u
	}
}

func setupDelegateKeyPair(logger *zap.Logger) {
	if oaenv.IsSet("OPENAUDIO_DELEGATE_PRIVATE_KEY", "delegatePrivateKey") {
		return
	}

	privKey, ownerWallet := keyGen()
	os.Setenv("OPENAUDIO_DELEGATE_PRIVATE_KEY", privKey)
	os.Setenv("OPENAUDIO_DELEGATE_WALLET", ownerWallet)
	logger.Info("Generated and set delegate key pair", zap.String("ownerWallet", ownerWallet))
}

// etlCoreBaseURL is where the embedded ETL reaches this node's own core
// service.
//
// It must track the port the echo server actually binds, which is
// OPENAUDIO_HTTP_PORT (see getEchoServerConfig). This previously derived the
// port from nodeEndpoint instead -- but nodeEndpoint is validated to carry no
// port at all, so that branch was dead and the URL always resolved to :80.
// Setting OPENAUDIO_HTTP_PORT therefore moved the server without moving the
// ETL, and the ETL failed to initialize against a node that was running
// perfectly well, reporting only "service not ready".
func etlCoreBaseURL() string {
	return fmt.Sprintf("http://localhost:%s", oaenv.Get(defaultHTTPPort, "OPENAUDIO_HTTP_PORT"))
}

func getEchoServerConfig(hostUrl *url.URL) serverConfig {
	httpPort := oaenv.Get(defaultHTTPPort, "OPENAUDIO_HTTP_PORT")
	httpsPort := oaenv.Get("443", "OPENAUDIO_HTTPS_PORT")
	hostname := hostUrl.Hostname()

	// TODO: this is all gross
	if hostname == "altego.net" && httpPort == "80" && httpsPort == "443" {
		httpPort = "5000"
	}

	tlsEnabled := true
	switch {
	case oaenv.Bool("OPENAUDIO_TLS_DISABLED"):
		tlsEnabled = false
	case hasSuffix(hostname, []string{"altego.net", "bdnodes.net", "staked.cloud"}):
		tlsEnabled = false
	case hostname == "localhost":
		tlsEnabled = true
		if !oaenv.IsSet("OPENAUDIO_TLS_SELF_SIGNED") {
			os.Setenv("OPENAUDIO_TLS_SELF_SIGNED", "true")
		}
	}
	// end gross

	return serverConfig{
		httpPort:   httpPort,
		httpsPort:  httpsPort,
		hostname:   hostname,
		tlsEnabled: tlsEnabled,
	}
}

func connectGET[Req any, Res any](
	handler func(ctx context.Context, req *connect.Request[Req]) (*connect.Response[Res], error),
) echo.HandlerFunc {
	return func(c echo.Context) error {
		queryParams := c.QueryParams()
		maxParams := 50

		if len(queryParams) > maxParams {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "too many query parameters"})
		}

		// Create new request instance and get protobuf reflection
		req := new(Req)
		msg, ok := any(req).(proto.Message)
		if !ok {
			return c.JSON(http.StatusInternalServerError, map[string]string{"error": "request type is not a proto.Message"})
		}

		msgReflect := msg.ProtoReflect()
		msgDesc := msgReflect.Descriptor()
		fields := msgDesc.Fields()

		// Map query parameters to protobuf fields using reflection
		for i := 0; i < fields.Len(); i++ {
			field := fields.Get(i)
			fieldName := string(field.Name())

			// Check if we have query params for this field
			if queryValues, exists := queryParams[fieldName]; exists && len(queryValues) > 0 {
				if err := setProtobufField(msgReflect, field, queryValues); err != nil {
					return c.JSON(http.StatusBadRequest, map[string]string{
						"error": fmt.Sprintf("failed to set field '%s': %v", fieldName, err),
					})
				}
			}
		}

		// Call the ConnectRPC handler
		resp, err := handler(c.Request().Context(), connect.NewRequest(req))
		if err != nil {
			return c.JSON(http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}

		respMsg, ok := any(resp.Msg).(proto.Message)
		if !ok {
			return c.JSON(http.StatusInternalServerError, map[string]string{"error": "response is not proto.Message"})
		}

		jsonBytes, err := marshalOpts.Marshal(respMsg)
		if err != nil {
			return c.JSON(http.StatusInternalServerError, map[string]string{"error": fmt.Sprintf("failed to marshal response: %v", err.Error())})
		}

		return c.JSONBlob(http.StatusOK, jsonBytes)
	}
}

// setProtobufField sets a protobuf field value based on query parameter values
func setProtobufField(msgReflect protoreflect.Message, field protoreflect.FieldDescriptor, values []string) error {
	switch field.Kind() {
	case protoreflect.Int64Kind:
		if field.Cardinality() == protoreflect.Repeated {
			// Handle repeated int64 ([]int64)
			list := msgReflect.NewField(field).List()
			for _, val := range values {
				i64, err := strconv.ParseInt(val, 10, 64)
				if err != nil {
					return fmt.Errorf("invalid int64 value '%s'", val)
				}
				list.Append(protoreflect.ValueOfInt64(i64))
			}
			msgReflect.Set(field, protoreflect.ValueOfList(list))
		} else {
			// Handle single int64
			i64, err := strconv.ParseInt(values[0], 10, 64)
			if err != nil {
				return fmt.Errorf("invalid int64 value '%s'", values[0])
			}
			msgReflect.Set(field, protoreflect.ValueOfInt64(i64))
		}

	case protoreflect.Int32Kind:
		if field.Cardinality() == protoreflect.Repeated {
			list := msgReflect.NewField(field).List()
			for _, val := range values {
				i32, err := strconv.ParseInt(val, 10, 32)
				if err != nil {
					return fmt.Errorf("invalid int32 value '%s'", val)
				}
				list.Append(protoreflect.ValueOfInt32(int32(i32)))
			}
			msgReflect.Set(field, protoreflect.ValueOfList(list))
		} else {
			i32, err := strconv.ParseInt(values[0], 10, 32)
			if err != nil {
				return fmt.Errorf("invalid int32 value '%s'", values[0])
			}
			msgReflect.Set(field, protoreflect.ValueOfInt32(int32(i32)))
		}

	case protoreflect.Uint64Kind:
		if field.Cardinality() == protoreflect.Repeated {
			list := msgReflect.NewField(field).List()
			for _, val := range values {
				u64, err := strconv.ParseUint(val, 10, 64)
				if err != nil {
					return fmt.Errorf("invalid uint64 value '%s'", val)
				}
				list.Append(protoreflect.ValueOfUint64(u64))
			}
			msgReflect.Set(field, protoreflect.ValueOfList(list))
		} else {
			u64, err := strconv.ParseUint(values[0], 10, 64)
			if err != nil {
				return fmt.Errorf("invalid uint64 value '%s'", values[0])
			}
			msgReflect.Set(field, protoreflect.ValueOfUint64(u64))
		}

	case protoreflect.FloatKind, protoreflect.DoubleKind:
		if field.Cardinality() == protoreflect.Repeated {
			list := msgReflect.NewField(field).List()
			for _, val := range values {
				f64, err := strconv.ParseFloat(val, 64)
				if err != nil {
					return fmt.Errorf("invalid float value '%s'", val)
				}
				if field.Kind() == protoreflect.FloatKind {
					list.Append(protoreflect.ValueOfFloat32(float32(f64)))
				} else {
					list.Append(protoreflect.ValueOfFloat64(f64))
				}
			}
			msgReflect.Set(field, protoreflect.ValueOfList(list))
		} else {
			f64, err := strconv.ParseFloat(values[0], 64)
			if err != nil {
				return fmt.Errorf("invalid float value '%s'", values[0])
			}
			if field.Kind() == protoreflect.FloatKind {
				msgReflect.Set(field, protoreflect.ValueOfFloat32(float32(f64)))
			} else {
				msgReflect.Set(field, protoreflect.ValueOfFloat64(f64))
			}
		}

	case protoreflect.BoolKind:
		if field.Cardinality() == protoreflect.Repeated {
			list := msgReflect.NewField(field).List()
			for _, val := range values {
				b, err := strconv.ParseBool(val)
				if err != nil {
					return fmt.Errorf("invalid bool value '%s'", val)
				}
				list.Append(protoreflect.ValueOfBool(b))
			}
			msgReflect.Set(field, protoreflect.ValueOfList(list))
		} else {
			b, err := strconv.ParseBool(values[0])
			if err != nil {
				return fmt.Errorf("invalid bool value '%s'", values[0])
			}
			msgReflect.Set(field, protoreflect.ValueOfBool(b))
		}

	case protoreflect.StringKind:
		if field.Cardinality() == protoreflect.Repeated {
			list := msgReflect.NewField(field).List()
			for _, val := range values {
				list.Append(protoreflect.ValueOfString(val))
			}
			msgReflect.Set(field, protoreflect.ValueOfList(list))
		} else {
			msgReflect.Set(field, protoreflect.ValueOfString(values[0]))
		}

	case protoreflect.MessageKind:
		// Handle specific message types we need for GET endpoints
		if field.Message().FullName() == "google.protobuf.Timestamp" {
			timestampStr := values[0]

			// Try multiple timestamp formats to maintain precision
			var parsedTime time.Time
			var err error

			// Try RFC3339 with nanoseconds first
			if parsedTime, err = time.Parse(time.RFC3339Nano, timestampStr); err != nil {
				// Fall back to RFC3339 without nanoseconds
				if parsedTime, err = time.Parse(time.RFC3339, timestampStr); err != nil {
					return fmt.Errorf("invalid timestamp format '%s': %v", timestampStr, err)
				}
				// If parsed without nanoseconds, ensure nanoseconds are 0
				// to match what would have been signed originally
				parsedTime = parsedTime.Truncate(time.Second)
			}

			// Create a new Timestamp message
			timestampMsg := msgReflect.NewField(field).Message()

			// Set seconds and nanos fields
			secondsField := timestampMsg.Descriptor().Fields().ByName("seconds")
			nanosField := timestampMsg.Descriptor().Fields().ByName("nanos")

			timestampMsg.Set(secondsField, protoreflect.ValueOfInt64(parsedTime.Unix()))
			timestampMsg.Set(nanosField, protoreflect.ValueOfInt32(int32(parsedTime.Nanosecond())))

			msgReflect.Set(field, protoreflect.ValueOfMessage(timestampMsg))
		} else {
			return fmt.Errorf("unsupported message type: %v", field.Message().FullName())
		}

	default:
		return fmt.Errorf("unsupported field type: %v", field.Kind())
	}

	return nil
}

func startEchoProxy(hostUrl *url.URL, logger *zap.Logger, coreService *coreServer.CoreService, storageService *server.StorageService, systemService *system.SystemService, ethService *eth.EthService, etlService *etlserver.ETLService, cfg *config.Config, mcpConfig mcp.Config) error {
	// Explorer console requires ETL to be enabled
	consoleEnabled := cfg.EnableExplorer && cfg.EnableETL && etlService != nil
	e := echo.New()
	e.HideBanner = true

	// Configure logger to skip internal ETL requests
	loggerConfig := middleware.LoggerConfig{
		Skipper: func(c echo.Context) bool {
			// Skip logging for internal ETL requests to Core service
			path := c.Request().URL.Path
			if strings.Contains(path, "/core.v1.CoreService/GetBlock") {
				return true
			}
			return false
		},
	}
	e.Use(middleware.LoggerWithConfig(loggerConfig), middleware.Recover(), common.InjectRealIP())

	rpcGroup := e.Group("")
	rpcGroup.Use(common.CORS())
	corePath, coreHandler := corev1connect.NewCoreServiceHandler(coreService, connectJSONOpt)
	rpcGroup.POST(corePath+"*", echo.WrapHandler(coreHandler))

	storagePath, storageHandler := storagev1connect.NewStorageServiceHandler(storageService, connectJSONOpt)
	rpcGroup.POST(storagePath+"*", echo.WrapHandler(storageHandler))

	systemPath, systemHandler := systemv1connect.NewSystemServiceHandler(systemService, connectJSONOpt)
	rpcGroup.POST(systemPath+"*", echo.WrapHandler(systemHandler))

	ethPath, ethHandler := ethv1connect.NewEthServiceHandler(ethService, connectJSONOpt)
	rpcGroup.POST(ethPath+"*", echo.WrapHandler(ethHandler))

	// Register ETL routes if enabled
	if cfg.EnableETL && etlService != nil {
		etlPath, etlHandler := etlv1connect.NewETLServiceHandler(etlService, connectJSONOpt)
		rpcGroup.POST(etlPath+"*", echo.WrapHandler(etlHandler))
	}

	// Initialize explorer console if enabled
	if consoleEnabled {
		c := explorer.NewExplorer(etlService, e, cfg.Environment)
		c.Initialize()
	}

	// register GET routes

	// core GET routes
	rpcGroup.GET(corev1connect.CoreServiceGetStatusProcedure, connectGET(coreService.GetStatus))
	rpcGroup.GET(corev1connect.CoreServiceGetNodeInfoProcedure, connectGET(coreService.GetNodeInfo))
	rpcGroup.GET(corev1connect.CoreServiceGetBlockProcedure, connectGET(coreService.GetBlock))
	rpcGroup.GET(corev1connect.CoreServiceGetBlocksProcedure, connectGET(coreService.GetBlocks))
	rpcGroup.GET(corev1connect.CoreServiceGetTransactionProcedure, connectGET(coreService.GetTransaction))
	rpcGroup.GET(corev1connect.CoreServiceGetStoredSnapshotsProcedure, connectGET(coreService.GetStoredSnapshots))
	rpcGroup.GET(corev1connect.CoreServiceGetRewardAttestationProcedure, connectGET(coreService.GetRewardAttestation))
	rpcGroup.GET(corev1connect.CoreServiceGetRewardsProcedure, connectGET(coreService.GetRewards))
	rpcGroup.GET(corev1connect.CoreServiceGetRewardSenderAttestationProcedure, connectGET(coreService.GetRewardSenderAttestation))

	// storage GET routes
	rpcGroup.GET(storagev1connect.StorageServiceGetIPDataProcedure, connectGET(storageService.GetIPData))
	rpcGroup.GET(storagev1connect.StorageServiceGetStatusProcedure, connectGET(storageService.GetStatus))

	// eth GET routes
	rpcGroup.GET(ethv1connect.EthServiceGetStatusProcedure, connectGET(ethService.GetStatus))
	rpcGroup.GET(ethv1connect.EthServiceGetRegisteredEndpointsProcedure, connectGET(ethService.GetRegisteredEndpoints))
	rpcGroup.GET(ethv1connect.EthServiceGetRegisteredEndpointsForServiceProviderProcedure, connectGET(ethService.GetRegisteredEndpointsForServiceProvider))
	rpcGroup.GET(ethv1connect.EthServiceGetRegisteredEndpointInfoProcedure, connectGET(ethService.GetRegisteredEndpointInfo))
	rpcGroup.GET(ethv1connect.EthServiceGetServiceProviderProcedure, connectGET(ethService.GetServiceProvider))
	rpcGroup.GET(ethv1connect.EthServiceGetServiceProvidersProcedure, connectGET(ethService.GetServiceProviders))
	rpcGroup.GET(ethv1connect.EthServiceGetStakingMetadataForServiceProviderProcedure, connectGET(ethService.GetStakingMetadataForServiceProvider))
	rpcGroup.GET(ethv1connect.EthServiceGetLatestFundingRoundProcedure, connectGET(ethService.GetLatestFundingRound))
	rpcGroup.GET(ethv1connect.EthServiceIsDuplicateDelegateWalletProcedure, connectGET(ethService.IsDuplicateDelegateWallet))
	rpcGroup.GET(ethv1connect.EthServiceGetActiveSlashProposalForAddressProcedure, connectGET(ethService.GetActiveSlashProposalForAddress))

	go func() {
		grpcServer := echo.New()
		grpcServerGroup := grpcServer.Group("")
		grpcServerGroup.Any(corePath+"*", echo.WrapHandler(coreHandler))
		grpcServerGroup.Any(storagePath+"*", echo.WrapHandler(storageHandler))
		grpcServerGroup.Any(systemPath+"*", echo.WrapHandler(systemHandler))
		grpcServerGroup.Any(ethPath+"*", echo.WrapHandler(ethHandler))
		if cfg.EnableETL && etlService != nil {
			etlPath, etlHandler := etlv1connect.NewETLServiceHandler(etlService, connectJSONOpt)
			grpcServerGroup.Any(etlPath+"*", echo.WrapHandler(etlHandler))
		}

		if cfg.EnableGRPCReflection {
			services := []string{
				corev1connect.CoreServiceName,
				storagev1connect.StorageServiceName,
				systemv1connect.SystemServiceName,
				ethv1connect.EthServiceName,
			}
			if cfg.EnableETL && etlService != nil {
				services = append(services, etlv1connect.ETLServiceName)
			}
			reflector := grpcreflect.NewStaticReflector(services...)
			reflectV1Path, reflectV1Handler := grpcreflect.NewHandlerV1(reflector)
			grpcServerGroup.Any(reflectV1Path+"*", echo.WrapHandler(reflectV1Handler))
			reflectV1AlphaPath, reflectV1AlphaHandler := grpcreflect.NewHandlerV1Alpha(reflector)
			grpcServerGroup.Any(reflectV1AlphaPath+"*", echo.WrapHandler(reflectV1AlphaHandler))
			logger.Info("gRPC reflection enabled")
		}

		// Create h2c-compatible server
		// cfg.GRPCladdr is parsed from OPENAUDIO_GRPC_LADDR but was never read
		// here, so the var was inert and two nodes could not share a host.
		grpcAddr := cfg.GRPCladdr
		if grpcAddr == "" {
			grpcAddr = ":50051"
		}
		h2cServer := &http.Server{
			Addr:    grpcAddr,
			Handler: h2c.NewHandler(grpcServer, &http2.Server{}),
		}

		// Losing this bind is close to invisible. The process keeps serving
		// Connect over HTTP/1.1 on the echo port, so health checks stay green,
		// while every gRPC/h2c client fails with "http2: frame too large, note
		// that the frame header looked like an HTTP/1.1 header". Log the
		// address so the cause is at least findable; whether an unbindable
		// port should be fatal is a separate call, since a node that exits on
		// a port clash is its own kind of outage.
		if err := h2cServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("grpc server failed", zap.String("addr", grpcAddr), zap.Error(err))
			return
		}
	}()

	baseRoutes := e.Group("")
	baseRoutes.Use(common.CORS())
	// Base route collides with console dashboard when explorer is enabled
	if !consoleEnabled {
		baseRoutes.GET("/", func(c echo.Context) error {
			return c.Redirect(http.StatusMovedPermanently, "/console")
		})
	}
	baseRoutes.GET("/console", func(c echo.Context) error {
		return c.Redirect(http.StatusMovedPermanently, "/console/overview")
	})
	baseRoutes.GET("/health-check", func(c echo.Context) error {
		return c.JSON(http.StatusOK, getHealthCheckResponse(hostUrl, coreService, storageService))
	})

	maxDiskUsed := oaenv.GetInt(0, "OPENAUDIO_HEALTH_CHECK_MAX_DISK_USED_PERCENT")
	baseRoutes.GET("/health_check", func(c echo.Context) error {
		status := coreDiskHealthStatus(c, cfg.RootDir, maxDiskUsed)
		return c.JSON(status, getHealthCheckResponse(hostUrl, coreService, storageService))
	})

	baseRoutes.GET("/consensus-check", func(c echo.Context) error {
		return handleConsensusCheck(c, coreService)
	})
	baseRoutes.GET("/consensus_check", func(c echo.Context) error {
		return handleConsensusCheck(c, coreService)
	})

	locationHandler := func(c echo.Context) error {
		type ipInfoResponse struct {
			Country string `json:"country"`
			Loc     string `json:"loc"`
		}

		response := struct {
			Country   string  `json:"country"`
			Version   string  `json:"version"`
			Latitude  float64 `json:"latitude"`
			Longitude float64 `json:"longitude"`
		}{
			Version: version.Version.Version,
		}

		// Check for env var overrides (useful for devnet)
		if lat := oaenv.String("OPENAUDIO_LATITUDE"); lat != "" {
			if lng := oaenv.String("OPENAUDIO_LONGITUDE"); lng != "" {
				response.Latitude, _ = strconv.ParseFloat(lat, 64)
				response.Longitude, _ = strconv.ParseFloat(lng, 64)
				response.Country = oaenv.String("OPENAUDIO_COUNTRY")
			}
		}

		// Fall back to ipinfo.io if no env override
		if response.Latitude == 0 && response.Longitude == 0 {
			resp, err := http.Get("https://ipinfo.io")
			if err == nil && resp.StatusCode == http.StatusOK {
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err == nil {
					var ipInfo ipInfoResponse
					if err := json.Unmarshal(body, &ipInfo); err == nil {
						response.Country = ipInfo.Country
						// parse lat long
						if loc := strings.Split(ipInfo.Loc, ","); len(loc) == 2 {
							response.Latitude, _ = strconv.ParseFloat(loc[0], 64)
							response.Longitude, _ = strconv.ParseFloat(loc[1], 64)
						}
					}
				}
			}
		}
		// dashboard expected format
		return c.JSON(http.StatusOK, map[string]interface{}{
			"data": response,
			"version": map[string]string{
				"version": version.Version.Version,
			},
		})
	}
	baseRoutes.GET("/version", locationHandler)
	baseRoutes.GET("/location", locationHandler)

	proxies := []proxyConfig{
		{"/console/*", "http://localhost:26659"},
		{"/core/*", "http://localhost:26659"},
	}
	if isUpTimeEnabled(hostUrl) {
		proxies = append(proxies, proxyConfig{"/d_api/*", "http://localhost:1996"})
	}
	if isStorageEnabled() {
		proxies = append(proxies, proxyConfig{"/*", "http://localhost:1991"})
	}

	// Proxy group does not have CORS middleware - we handle CORS via ModifyResponse
	proxyGroup := e.Group("")
	for _, proxy := range proxies {
		target, err := url.Parse(proxy.target)
		if err != nil {
			logger.Error("Failed to parse URL", zap.Error(err))
			continue
		}
		reverseProxy := httputil.NewSingleHostReverseProxy(target)
		reverseProxy.ModifyResponse = func(resp *http.Response) error {
			// Replace CORS headers to ensure no duplicates
			common.ReplaceCORSHeaders(resp)
			return nil
		}
		proxyGroup.Any(proxy.path, echo.WrapHandler(reverseProxy))
	}

	// The Audius MCP server answers its own CORS and streams responses, so
	// its routes skip the CORS rewrite above. Echo matches these before the
	// storage catch-all.
	if mcpConfig.Enabled {
		target, err := url.Parse(mcpConfig.TargetURL())
		if err != nil {
			logger.Error("Failed to parse MCP URL", zap.Error(err))
		} else {
			mcpProxy := echo.WrapHandler(httputil.NewSingleHostReverseProxy(target))
			for _, route := range mcp.Routes() {
				proxyGroup.Any(route, mcpProxy)
			}
		}
	}

	config := getEchoServerConfig(hostUrl)

	if config.tlsEnabled {
		return startWithTLS(e, config.httpPort, config.httpsPort, hostUrl, logger)
	}
	return e.Start(":" + config.httpPort)
}

func startWithTLS(e *echo.Echo, httpPort, httpsPort string, hostUrl *url.URL, logger *zap.Logger) error {
	useSelfSigned := oaenv.Bool("OPENAUDIO_TLS_SELF_SIGNED")

	if useSelfSigned {
		logger.Info("Using self-signed certificate")
		cert, key, err := generateSelfSignedCert(hostUrl.Hostname())
		if err != nil {
			logger.Error("Failed to generate self-signed certificate", zap.Error(err))
			return fmt.Errorf("failed to generate self-signed certificate: %v", err)
		}

		certDir := oaenv.Get(config.DefaultCoreRootDir, "OPENAUDIO_CORE_ROOT_DIR", "audius_core_root_dir") + "/echo/certs"
		logger.Info("Creating certificate directory", zap.String("dir", certDir))
		if err := os.MkdirAll(certDir, 0755); err != nil {
			logger.Error("Failed to create certificate directory", zap.Error(err))
			return fmt.Errorf("failed to create certificate directory: %v", err)
		}

		certFile := certDir + "/cert.pem"
		keyFile := certDir + "/key.pem"

		logger.Info("Writing certificate to", zap.String("path", certFile))
		if err := os.WriteFile(certFile, cert, 0644); err != nil {
			logger.Error("Failed to write cert file", zap.Error(err))
			return fmt.Errorf("failed to write cert file: %v", err)
		}

		logger.Info("Writing private key to", zap.String("path", keyFile))
		if err := os.WriteFile(keyFile, key, 0600); err != nil {
			logger.Error("Failed to write key file", zap.Error(err))
			return fmt.Errorf("failed to write key file: %v", err)
		}

		tlsCert, err := tls.X509KeyPair(cert, key)
		if err != nil {
			logger.Error("Failed to load X509 key pair", zap.Error(err))
			return fmt.Errorf("failed to load X509 key pair: %v", err)
		}
		go func() {
			tlsConfig := &tls.Config{
				NextProtos: []string{"h2"},
			}
			tlsConfig.Certificates = []tls.Certificate{
				tlsCert,
			}

			h2Server := &http2.Server{}
			server := &http.Server{
				Addr:      ":" + httpsPort,
				Handler:   e,
				TLSConfig: tlsConfig,
			}

			http2.ConfigureServer(server, h2Server)

			if err := server.ListenAndServeTLS(certFile, keyFile); err != nil && err != http.ErrServerClosed {
				logger.Error("Failed to start HTTPS server", zap.Error(err))
			}
		}()

		logger.Info("Starting HTTPS server", zap.String("port", httpsPort))
		return e.Start(":" + httpPort)
	}

	whitelist := []string{hostUrl.Hostname(), "localhost"}
	addrs, _ := net.InterfaceAddrs()
	for _, addr := range addrs {
		if ipnet, ok := addr.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
			if ip4 := ipnet.IP.To4(); ip4 != nil {
				whitelist = append(whitelist, ip4.String())
			}
		}
	}

	logger.Info("TLS host whitelist: " + strings.Join(whitelist, ", "))
	e.AutoTLSManager.HostPolicy = autocert.HostWhitelist(whitelist...)
	e.AutoTLSManager.Cache = autocert.DirCache(oaenv.Get(config.DefaultCoreRootDir, "OPENAUDIO_CORE_ROOT_DIR", "audius_core_root_dir") + "/echo/cache")
	e.Pre(middleware.HTTPSRedirect())

	eg := errgroup.Group{}

	eg.Go(func() error {
		return e.StartAutoTLS(":" + httpsPort)
	})

	eg.Go(func() error {
		h2s := &http2.Server{}
		h1s := &http.Server{
			Addr:    ":" + httpPort,
			Handler: h2c.NewHandler(e, h2s),
		}
		return h1s.ListenAndServe()
	})

	return eg.Wait()
}

func generateSelfSignedCert(hostname string) ([]byte, []byte, error) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}

	notBefore := time.Now()
	notAfter := notBefore.Add(365 * 24 * time.Hour) // Valid for 1 year

	serialNumberLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serialNumber, err := rand.Int(rand.Reader, serialNumberLimit)
	if err != nil {
		return nil, nil, err
	}

	template := x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			Organization: []string{"Audius Self-Signed Certificate"},
			CommonName:   hostname,
		},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{hostname, "localhost"},
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, &template, &template, &privateKey.PublicKey, privateKey)
	if err != nil {
		return nil, nil, err
	}

	certPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: derBytes,
	})

	privateKeyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(privateKey),
	})

	return certPEM, privateKeyPEM, nil
}

// TODO: I don't love this, but it is kinof the only way to make this work rn
func isCoreOnly() bool {
	return oaenv.Bool("OPENAUDIO_CORE_ONLY")
}

func isUpTimeEnabled(hostUrl *url.URL) bool {
	return hostUrl.Hostname() != "localhost"
}

// TODO: I don't love this, but it works safely for now
func isStorageEnabled() bool {
	if isCoreOnly() {
		return false
	}
	if oaenv.String("OPENAUDIO_STORAGE_ENABLED") == "false" {
		return false
	}
	return true
}

func keyGen() (string, string) {
	privateKey, err := crypto.GenerateKey()
	if err != nil {
		log.Fatalf("Failed to generate private key: %v", err)
	}
	privateKeyBytes := crypto.FromECDSA(privateKey)
	return hex.EncodeToString(privateKeyBytes), crypto.PubkeyToAddress(privateKey.PublicKey).Hex()
}

func hasSuffix(domain string, suffixes []string) bool {
	for _, suffix := range suffixes {
		if strings.HasSuffix(domain, suffix) {
			return true
		}
	}
	return false
}

func getHealthCheckResponse(hostUrl *url.URL, coreService *coreServer.CoreService, storageService *server.StorageService) map[string]interface{} {
	// Get health data from storage service
	storageResponse := map[string]interface{}{
		"enabled": isStorageEnabled(),
	}
	if isStorageEnabled() && storageService != nil {
		storageData, err := storageService.GetMediorumHealth()
		if err == nil {
			dataBytes, err := json.Marshal(storageData)
			if err == nil {
				var storageDataMap map[string]interface{}
				json.Unmarshal(dataBytes, &storageDataMap)
				storageResponse = storageDataMap
			}
		} else {
			storageResponse["error"] = err.Error()
		}
	}
	response := map[string]interface{}{
		"git":       oaenv.String("OPENAUDIO_GIT_SHA", "GIT_SHA"),
		"hostname":  hostUrl.Hostname(),
		"timestamp": time.Now().UTC(),
		"uptime":    time.Since(startTime).String(),
		"storage":   storageResponse,
		// TODO: legacy version data for uptime and upload health check
		"data": map[string]interface{}{
			"version":      version.Version.Version,
			"diskHasSpace": storageResponse["diskHasSpace"],
		},
	}

	// Get health data from core service
	coreResponse := map[string]interface{}{}
	if !coreService.IsReady() {
		coreResponse["error"] = "core service not ready"
		coreResponse["healthy"] = false
		coreResponse["timestamp"] = time.Now().UTC()
		response["core"] = coreResponse
	} else {
		statusResp, err := coreService.GetStatus(context.Background(), connect.NewRequest(&v1.GetStatusRequest{}))
		if err == nil {
			healthBytes, _ := json.Marshal(statusResp.Msg)
			var coreMap map[string]interface{}
			json.Unmarshal(healthBytes, &coreMap)
			delete(coreMap, "git")
			response["core"] = coreMap
		} else {
			coreResponse["error"] = err.Error()
			response["core"] = coreResponse
		}
	}

	// Sign the response
	cfg := coreService.GetConfig()
	signatureHex := "private key not set (should only happen on local dev)!"
	signer := ""
	if cfg != nil {
		signer = cfg.WalletAddress
		if cfg.EthereumKey != nil {
			// Marshal the entire response to JSON
			responseBytes, err := json.Marshal(response)
			if err == nil {
				// Sort the JSON using JCS
				responseBytesSorted, err := jcs.Transform(responseBytes)
				if err == nil {
					sig, err := signature.SignBytes(responseBytesSorted, cfg.EthereumKey)
					if err == nil {
						signatureHex = fmt.Sprintf("0x%s", hex.EncodeToString(sig))
					}
				}
			}
		}
	}
	response["signature"] = signatureHex
	response["signer"] = signer

	return response
}
