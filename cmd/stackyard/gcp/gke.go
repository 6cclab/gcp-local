package gcp

import (
	"encoding/base64"
	"fmt"
	"os"

	container "cloud.google.com/go/container/apiv1"
	pb "cloud.google.com/go/container/apiv1/containerpb"
	"github.com/spf13/cobra"
	"google.golang.org/api/option"
	"k8s.io/client-go/tools/clientcmd"
	clientapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
)

func newGKECmd(configPath *string) *cobra.Command {
	root := &cobra.Command{Use: "gke", Short: "Connect to local GKE clusters"}
	var project, location string
	kubeconfig := &cobra.Command{
		Use:   "kubeconfig CLUSTER",
		Short: "Write a kubeconfig with a local bearer token to stdout",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := gcplocal.LoadConfig(*configPath)
			if err != nil {
				return err
			}
			rs, err := readRunState()
			if err != nil || !rs.running() || rs.URL("gke") == "" {
				return fmt.Errorf("GKE is unavailable. Start gcp-local with GKE enabled.")
			}
			if project == "" {
				project = cfg.DefaultProject
			}
			ctx := cmd.Context()
			client, err := container.NewClusterManagerRESTClient(ctx, option.WithEndpoint(rs.URL("gke")), option.WithoutAuthentication())
			if err != nil {
				return err
			}
			defer client.Close()
			cluster, err := client.GetCluster(ctx, &pb.GetClusterRequest{Name: fmt.Sprintf("projects/%s/locations/%s/clusters/%s", project, location, args[0])})
			if err != nil {
				return err
			}
			if cluster.Endpoint == "" || cluster.GetMasterAuth().GetClusterCaCertificate() == "" {
				return fmt.Errorf("Cluster %s has no Kubernetes endpoint yet. Check its status and try again.", cluster.Name)
			}
			token := os.Getenv("GCP_LOCAL_GKE_TOKEN")
			if token == "" {
				token = iamcheck.AdminToken
			}
			return writeKubeconfig(cmd, project, token, cluster)
		},
	}
	kubeconfig.Flags().StringVar(&project, "project", "", "cluster project (defaults to gcp-local's project)")
	kubeconfig.Flags().StringVar(&location, "location", "", "cluster zone or region")
	_ = kubeconfig.MarkFlagRequired("location")
	root.AddCommand(kubeconfig)
	return root
}

func writeKubeconfig(cmd *cobra.Command, project, token string, c *pb.Cluster) error {
	name := "gke_" + project + "_" + c.Location + "_" + c.Name
	config := clientapi.NewConfig()
	config.CurrentContext = name
	cluster := &clientapi.Cluster{Server: "https://" + c.Endpoint}
	ca, err := base64.StdEncoding.DecodeString(c.MasterAuth.ClusterCaCertificate)
	if err != nil {
		return err
	}
	cluster.CertificateAuthorityData = ca
	config.Clusters[name] = cluster
	config.AuthInfos[name] = &clientapi.AuthInfo{Token: token}
	config.Contexts[name] = &clientapi.Context{Cluster: name, AuthInfo: name}
	data, err := clientcmd.Write(*config)
	if err != nil {
		return err
	}
	_, err = cmd.OutOrStdout().Write(data)
	return err
}
