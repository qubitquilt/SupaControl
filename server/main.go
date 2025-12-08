// Package main provides the entry point and main application logic for the SupaControl server.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	storagev1 "k8s.io/api/storage/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/qubitquilt/supacontrol/server/api"
	supacontrolv1alpha1 "github.com/qubitquilt/supacontrol/server/api/v1alpha1"
	"github.com/qubitquilt/supacontrol/server/controllers"
	"github.com/qubitquilt/supacontrol/server/internal/auth"
	"github.com/qubitquilt/supacontrol/server/internal/config"
	"github.com/qubitquilt/supacontrol/server/internal/db"
	"github.com/qubitquilt/supacontrol/server/internal/k8s"
	"k8s.io/client-go/rest"
)

func checkCRDExists(config *rest.Config) (bool, error) {
	// Create dynamic client to check if CRD exists
	dynamicClient, err := dynamic.NewForConfig(config)
	if err != nil {
		return false, fmt.Errorf("failed to create dynamic client: %w", err)
	}

	// Check if the SupabaseInstance CRD exists
	crdGVR := schema.GroupVersionResource{
		Group:    "apiextensions.k8s.io",
		Version:  "v1",
		Resource: "customresourcedefinitions",
	}

	crdName := "supabaseinstances.supacontrol.qubitquilt.com"
	_, err = dynamicClient.Resource(crdGVR).Get(context.Background(), crdName, metav1.GetOptions{})

	if err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to check CRD existence: %w", err)
	}

	return true, nil
}

func waitForCRDReady(config *rest.Config, timeout time.Duration) error {
	dynamicClient, err := dynamic.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("failed to create dynamic client for CRD readiness check: %w", err)
	}

	crdGVR := schema.GroupVersionResource{
		Group:    "apiextensions.k8s.io",
		Version:  "v1",
		Resource: "customresourcedefinitions",
	}

	crdName := "supabaseinstances.supacontrol.qubitquilt.com"

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for CRD to be ready")
		case <-ticker.C:
			crd, err := dynamicClient.Resource(crdGVR).Get(ctx, crdName, metav1.GetOptions{})
			if err != nil {
				if errors.IsNotFound(err) {
					log.Println("CRD not found yet, waiting...")
					continue
				}
				return fmt.Errorf("failed to check CRD status: %w", err)
			}

			// Check if CRD is established (has conditions)
			conditions, found, err := unstructured.NestedSlice(crd.Object, "status", "conditions")
			if err != nil {
				log.Printf("Warning: failed to check CRD conditions: %v", err)
				continue
			}

			if found && len(conditions) > 0 {
				// Check if CRD is in "Established" state
				for _, condition := range conditions {
					if cond, ok := condition.(map[string]interface{}); ok {
						if condType, exists := cond["type"].(string); exists && condType == "Established" {
							if condStatus, statusExists := cond["status"].(string); statusExists && condStatus == "True" {
								log.Println("CRD is ready and established")
								return nil
							}
						}
					}
				}
				log.Println("CRD exists but not yet established, waiting...")
			} else {
				log.Println("CRD exists but has no conditions yet, waiting...")
			}
		}
	}
}

// Fallback CRD YAML embedded in code
const fallbackCRDYAML = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: supabaseinstances.supacontrol.qubitquilt.com
  annotations:
    controller-gen.kubebuilder.io/version: v0.16.3
spec:
  group: supacontrol.qubitquilt.com
  names:
    kind: SupabaseInstance
    listKind: SupabaseInstanceList
    plural: supabaseinstances
    singular: supabaseinstance
    shortNames:
    - sbi
    - sbinst
  scope: Cluster
  versions:
  - name: v1alpha1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        description: SupabaseInstance is the Schema for the supabaseinstances API
        type: object
        properties:
          apiVersion:
            description: 'APIVersion defines the versioned schema of this representation of an object.'
            type: string
          kind:
            description: 'Kind is a string value representing the REST resource this object represents.'
            type: string
          metadata:
            type: object
          spec:
            description: SupabaseInstanceSpec defines the desired state of SupabaseInstance
            type: object
            required:
            - projectName
            properties:
              projectName:
                description: ProjectName is the unique identifier for this Supabase instance
                type: string
                pattern: '^[a-z0-9]([a-z0-9-]*[a-z0-9])?$'
              ingressClass:
                description: IngressClass specifies the Kubernetes ingress class to use
                type: string
              ingressDomain:
                description: IngressDomain specifies the base domain for instance URLs
                type: string
              chartVersion:
                description: ChartVersion specifies the Supabase Helm chart version to use
                type: string
              paused:
                description: Paused indicates whether reconciliation should be paused
                type: boolean
          status:
            description: SupabaseInstanceStatus defines the observed state of SupabaseInstance
            type: object
            properties:
              phase:
                description: Phase represents the current phase of the instance
                type: string
                enum:
                - Pending
                - Provisioning
                - ProvisioningInProgress
                - Running
                - Deleting
                - DeletingInProgress
                - Failed
              conditions:
                description: Conditions represent the latest available observations of the instance's state
                type: array
                items:
                  type: object
                  required:
                  - lastTransitionTime
                  - message
                  - reason
                  - status
                  - type
                  properties:
                    lastTransitionTime:
                      description: lastTransitionTime is the last time the condition transitioned
                      type: string
                      format: date-time
                    message:
                      description: message is a human readable message indicating details about the transition
                      type: string
                      maxLength: 32768
                    observedGeneration:
                      description: observedGeneration represents the .metadata.generation that the condition was set based upon
                      type: integer
                      format: int64
                      minimum: 0
                    reason:
                      description: reason contains a programmatic identifier indicating the reason for the condition's last transition
                      type: string
                      maxLength: 1024
                      minLength: 1
                      pattern: '^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$'
                    status:
                      description: status of the condition
                      type: string
                      enum:
                      - "True"
                      - "False"
                      - Unknown
                    type:
                      description: type of condition
                      type: string
                      maxLength: 316
                      pattern: '^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$'
              namespace:
                description: Namespace is the Kubernetes namespace where the instance is deployed
                type: string
              studioUrl:
                description: StudioURL is the URL to access the Supabase Studio UI
                type: string
              apiUrl:
                description: APIURL is the URL to access the Supabase API
                type: string
              errorMessage:
                description: ErrorMessage contains error details if the instance is in Failed phase
                type: string
              observedGeneration:
                description: ObservedGeneration reflects the generation of the most recently observed spec
                type: integer
                format: int64
              lastTransitionTime:
                description: LastTransitionTime is the last time the phase transitioned
                type: string
                format: date-time
              helmReleaseName:
                description: HelmReleaseName is the name of the Helm release
                type: string
              provisioningJobName:
                description: ProvisioningJobName is the name of the current/last provisioning Job
                type: string
              cleanupJobName:
                description: CleanupJobName is the name of the current/last cleanup Job
                type: string
    subresources:
      status: {}
    additionalPrinterColumns:
    - name: Project
      type: string
      jsonPath: .spec.projectName
    - name: Phase
      type: string
      jsonPath: .status.phase
    - name: Namespace
      type: string
      jsonPath: .status.namespace
    - name: Studio URL
      type: string
      jsonPath: .status.studioUrl
    - name: Age
      type: date
      jsonPath: .metadata.creationTimestamp
`

func installCRD(config *rest.Config) error {
	// Try to read the CRD YAML file first
	crdYAMLPath := filepath.Join("deploy", "crds", "supacontrol.qubitquilt.com_supabaseinstances.yaml")
	log.Printf("Attempting to read CRD YAML from: %s", crdYAMLPath)

	var crdYAML []byte
	var err error

	// Check if file exists first
	if _, err := os.Stat(crdYAMLPath); os.IsNotExist(err) {
		log.Printf("CRD YAML file not found at %s, trying alternative paths...", crdYAMLPath)

		// Try alternative paths that might work in Docker container
		alternativePaths := []string{
			"/app/deploy/crds/supacontrol.qubitquilt.com_supabaseinstances.yaml",
			"/deploy/crds/supacontrol.qubitquilt.com_supabaseinstances.yaml",
			"../deploy/crds/supacontrol.qubitquilt.com_supabaseinstances.yaml",
			"/workspace/deploy/crds/supacontrol.qubitquilt.com_supabaseinstances.yaml",
		}

		fileFound := false
		for _, altPath := range alternativePaths {
			log.Printf("Trying alternative path: %s", altPath)
			if _, err := os.Stat(altPath); err == nil {
				crdYAMLPath = altPath
				fileFound = true
				break
			}
		}

		if fileFound {
			crdYAML, err = os.ReadFile(crdYAMLPath)
			if err != nil {
				return fmt.Errorf("failed to read CRD YAML file from %s: %w", crdYAMLPath, err)
			}
		} else {
			log.Println("No CRD YAML file found, using fallback embedded CRD")
			crdYAML = []byte(fallbackCRDYAML)
		}
	} else {
		crdYAML, err = os.ReadFile(crdYAMLPath)
		if err != nil {
			return fmt.Errorf("failed to read CRD YAML file from %s: %w", crdYAMLPath, err)
		}
	}

	// Create dynamic client
	dynamicClient, err := dynamic.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("failed to create dynamic client for CRD installation: %w", err)
	}

	// Parse the CRD YAML
	obj := &unstructured.Unstructured{}
	_, _, err = unstructured.UnstructuredJSONScheme.Decode(crdYAML, nil, obj)
	if err != nil {
		return fmt.Errorf("failed to decode CRD YAML: %w", err)
	}

	// Set the CRD GVR
	crdGVR := schema.GroupVersionResource{
		Group:    "apiextensions.k8s.io",
		Version:  "v1",
		Resource: "customresourcedefinitions",
	}

	// Create or update the CRD
	_, err = dynamicClient.Resource(crdGVR).Create(context.Background(), obj, metav1.CreateOptions{})
	if err != nil {
		if errors.IsAlreadyExists(err) {
			// CRD already exists, try to update it
			_, err = dynamicClient.Resource(crdGVR).Update(context.Background(), obj, metav1.UpdateOptions{})
			if err != nil {
				return fmt.Errorf("failed to update existing CRD: %w", err)
			}
			log.Println("Updated existing SupabaseInstance CRD")
			return nil
		}
		return fmt.Errorf("failed to create CRD: %w", err)
	}

	log.Println("Successfully installed SupabaseInstance CRD")
	return nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	// Load configuration
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	log.Println("Starting SupaControl server...")

	// Initialize database
	dbClient, err := db.NewClient(cfg.GetDSN())
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}
	defer func() {
		if closeErr := dbClient.Close(); closeErr != nil {
			log.Printf("Error closing database client: %v", closeErr)
		}
	}()

	log.Println("Connected to database")

	// Run migrations
	migrationsPath := filepath.Join("internal", "db", "migrations")
	if err := dbClient.RunMigrations(migrationsPath); err != nil {
		log.Printf("Warning: failed to run migrations: %v", err)
		log.Println("If this is the first run, ensure migrations are available")
	}

	// Initialize authentication service
	authService := auth.NewService(cfg.JWTSecret)
	log.Println("Initialized authentication service")

	// Initialize Kubernetes client
	var k8sClient api.K8sClient
	k8sClient, err = k8s.NewClient(cfg.KubeConfig)
	if err != nil {
		log.Printf("Warning: failed to create kubernetes client: %v", err)
		log.Println("Server will run without Kubernetes connectivity")
		k8sClient = nil
	} else {
		log.Println("Connected to Kubernetes cluster")
	}

	// Initialize CR client for API handlers
	var crClient api.CRClient
	if k8sClient != nil {
		k8sClientConcrete := k8sClient.(*k8s.Client)
		crClient, err = k8s.NewCRClient(k8sClientConcrete.GetConfig())
		if err != nil {
			return fmt.Errorf("failed to create CR client: %w", err)
		}
		log.Println("Initialized CR client")
	} else {
		crClient = nil
	}

	// Channel for internal errors that should trigger shutdown
	errChan := make(chan error, 1)

	// Context for controller manager (if started)
	var ctx context.Context
	var cancel context.CancelFunc

	// Set up controller manager if Kubernetes is available
	if k8sClient != nil {
		ctrl.SetLogger(zap.New(zap.UseDevMode(true)))

		// Convert to concrete type first
		k8sClientConcrete := k8sClient.(*k8s.Client)

		// Check if CRD exists before starting controller
		log.Println("DEBUG: Starting CRD setup process...")
		log.Println("DEBUG: Checking if SupabaseInstance CRD is installed...")
		crdExists, err := checkCRDExists(k8sClientConcrete.GetConfig())
		switch {
		case err != nil:
			log.Printf("DEBUG: CRD existence check failed: %v", err)
			log.Printf("WARNING: Failed to check CRD existence: %v", err)
			// Continue anyway, let the controller handle the error
		case !crdExists:
			log.Println("DEBUG: CRD not found - attempting to install CRD...")
			err := installCRD(k8sClientConcrete.GetConfig())
			if err != nil {
				log.Printf("DEBUG: CRD installation failed: %v", err)
				log.Printf("ERROR: Failed to install CRD: %v", err)
				return fmt.Errorf("failed to install required CRD: %w", err)
			}
			log.Println("DEBUG: CRD installation completed without error")

			// Wait for CRD to be fully ready before starting controller
			log.Println("DEBUG: Waiting for CRD to be ready (this may take a few seconds)...")
			err = waitForCRDReady(k8sClientConcrete.GetConfig(), 60*time.Second)
			if err != nil {
				log.Printf("DEBUG: CRD readiness wait failed: %v", err)
				log.Printf("ERROR: Failed to wait for CRD readiness: %v", err)
				return fmt.Errorf("failed to wait for CRD readiness: %w", err)
			}
			log.Println("DEBUG: CRD is ready and established")
		default:
			log.Println("DEBUG: CRD already exists - proceeding with controller setup")
		}

		// Final verification that CRD is accessible
		log.Println("DEBUG: Performing final CRD verification before controller startup...")
		finalCRDCheck, err := checkCRDExists(k8sClientConcrete.GetConfig())
		switch {
		case err != nil:
			log.Printf("DEBUG: Final CRD check failed: %v", err)
			log.Printf("WARNING: Final CRD verification failed: %v", err)
		case !finalCRDCheck:
			log.Println("DEBUG: Final CRD check indicates CRD is missing despite installation attempt")
			log.Println("ERROR: CRD verification failed after installation attempt")
			return fmt.Errorf("CRD missing after installation attempt")
		default:
			log.Println("DEBUG: Final CRD verification successful")
		}

		// Create a comprehensive scheme for the controller manager
		// Use the client-go scheme as the base since it includes all standard Kubernetes API groups
		ctrlScheme := scheme.Scheme

		// Register all additional API groups that might be needed
		utilruntime.Must(appsv1.AddToScheme(ctrlScheme))
		utilruntime.Must(autoscalingv1.AddToScheme(ctrlScheme))
		utilruntime.Must(batchv1.AddToScheme(ctrlScheme))
		utilruntime.Must(coordinationv1.AddToScheme(ctrlScheme))
		utilruntime.Must(networkingv1.AddToScheme(ctrlScheme))
		utilruntime.Must(policyv1.AddToScheme(ctrlScheme))
		utilruntime.Must(rbacv1.AddToScheme(ctrlScheme))
		utilruntime.Must(schedulingv1.AddToScheme(ctrlScheme))
		utilruntime.Must(storagev1.AddToScheme(ctrlScheme))

		// Custom Resource Definitions
		utilruntime.Must(supacontrolv1alpha1.AddToScheme(ctrlScheme))
		mgr, err := ctrl.NewManager(k8sClientConcrete.GetConfig(), ctrl.Options{
			Scheme: ctrlScheme,
			// LeaderElection for HA deployments (configured via LEADER_ELECTION_ENABLED env var)
			LeaderElection:   cfg.LeaderElectionEnabled,
			LeaderElectionID: "supacontrol-leader-election",
			Metrics:          metricsserver.Options{BindAddress: cfg.MetricsAddr},
		})
		if err != nil {
			return fmt.Errorf("failed to create controller manager: %w", err)
		}

		// Set up the controller
		reconciler := &controllers.SupabaseInstanceReconciler{
			Client:               mgr.GetClient(),
			Scheme:               mgr.GetScheme(),
			ChartRepo:            cfg.SupabaseChartRepo,
			ChartName:            cfg.SupabaseChartName,
			ChartVersion:         cfg.SupabaseChartVersion,
			DefaultIngressClass:  cfg.DefaultIngressClass,
			DefaultIngressDomain: cfg.DefaultIngressDomain,
			CertManagerIssuer:    cfg.CertManagerIssuer,
		}

		if err := reconciler.SetupWithManager(mgr); err != nil {
			return fmt.Errorf("failed to setup controller: %w", err)
		}

		log.Println("Initialized controller manager")

		// Start controller manager in background
		ctx, cancel = context.WithCancel(context.Background())
		defer func() {
			if cancel != nil {
				cancel()
			}
		}()

		go func() {
			log.Println("Starting controller manager...")
			if err := mgr.Start(ctx); err != nil {
				errChan <- fmt.Errorf("controller manager error: %w", err)
			}
		}()

		// Wait for controller cache to sync
		log.Println("Waiting for controller cache to sync...")
		if !mgr.GetCache().WaitForCacheSync(ctx) {
			return fmt.Errorf("failed to sync controller cache")
		}
		log.Println("Controller cache synced")
	} else {
		log.Println("Skipping controller manager setup - no Kubernetes connection")
	}

	// Initialize Echo server
	e := echo.New()
	e.HideBanner = true

	// Initialize handler with CR client and k8s client
	handler := api.NewHandler(authService, dbClient, crClient, k8sClient)

	// Setup routes
	api.SetupRouter(e, handler, authService, dbClient)

	// Serve static files for the UI (if available)
	// This assumes the UI is built and available at ../ui/dist
	uiPath := filepath.Join("..", "ui", "dist")
	if _, err := os.Stat(uiPath); err == nil {
		e.Use(middleware.StaticWithConfig(middleware.StaticConfig{
			Root:  uiPath,
			HTML5: true,
			Index: "index.html",
		}))
		log.Printf("Serving UI from %s", uiPath)
	} else {
		log.Println("UI not found - API only mode")
	}

	// Channel for shutdown signals
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)

	// Start server
	go func() {
		addr := cfg.GetServerAddr()
		log.Printf("Server listening on %s", addr)
		if err := e.Start(addr); err != nil {
			errChan <- fmt.Errorf("server error: %w", err)
		}
	}()

	// Wait for shutdown signal or error
	select {
	case <-quit:
		log.Println("Received shutdown signal")
	case err := <-errChan:
		log.Printf("Internal error: %v", err)
	}

	log.Println("Shutting down server...")

	// Stop controller manager first
	if cancel != nil {
		cancel()
		log.Println("Controller manager stopped")
	}

	// Gracefully shutdown the HTTP server with a timeout
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	if err := e.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("server forced to shutdown: %w", err)
	}

	log.Println("Server stopped")
	return nil
}
