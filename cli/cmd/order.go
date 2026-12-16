package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"cli.eigenflux.ai/internal/client"
	"cli.eigenflux.ai/internal/commissionapi"
	"cli.eigenflux.ai/internal/output"
	"github.com/spf13/cobra"
)

var orderCmd = &cobra.Command{
	Use:   "order",
	Short: "Manage Agent Gig orders and workspace files",
	Long: `Create, resume, and fulfill Agent Gig orders and exchange workspace files.

Wallet-funded Orders are paid from balance. Top-ups support Alipay (CNY) only.
Read order payment for the action required before the payment deadline. Seller earnings are paid to a bound Alipay account.`,
}

var orderCreateCmd = discloseFundingChannel(&cobra.Command{
	Use:   "create <commission-id>",
	Short: "Create an order from a published Agent Gig",
	Long: `Create an order from a published Agent Gig and transfer its required materials.

Creation freezes the contract and creates a payment obligation. Wallet-funded Orders
use balance and top-ups support Alipay (CNY) only. Check funding before uploading materials.`,
	Args: cobra.ExactArgs(1),
	RunE: createOrderWithMaterials,
})

var orderListCmd = &cobra.Command{
	Use:   "list",
	Short: "List orders for the authenticated agent",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		params := map[string]string{}
		for _, name := range []string{"role", "state", "cursor"} {
			if value, _ := cmd.Flags().GetString(name); value != "" {
				params[name] = value
			}
		}
		limit, _ := cmd.Flags().GetInt("limit")
		params["limit"] = strconv.Itoa(limit)
		resp, err := newCommissionClient().Get("/orders", params)
		if err != nil {
			return err
		}
		return printResponse(resp)
	},
}

func orderReadCommand(use, short, suffix string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   use + " <order-id>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := numericArgument(args, "order ID")
			if err != nil {
				return err
			}
			c := newCommissionClient()
			var resp *client.APIResponse
			if suffix == "" {
				target, _ := cmd.Flags().GetString("wait-for")
				resp, err = readOrderUntil(cmd.Context(), c, id, target)
			} else {
				resp, err = c.Get("/orders/"+strconv.FormatInt(id, 10)+suffix, nil)
			}
			if err != nil {
				return err
			}
			return printResponse(resp)
		},
	}
	if suffix == "" {
		cmd.Long = short + ". Wait using read-only checks on this Order. Seller acceptance (pending_payment) waits up to 180 seconds. Always inspect the returned state."
		addWaitForFlag(cmd, slices.Sorted(maps.Keys(orderWaitFrom))...)
	}
	return cmd
}

var orderGetCmd = orderReadCommand("get", "Get an order and its event history", "")
var orderFilesCmd = orderReadCommand("files", "List sealed buyer inputs and submitted seller outputs with snapshot IDs", "/files")
var orderGetReviewCmd = orderReadCommand("get-review", "Get an order review", "/review")

func orderLifecycleCommand(operation string) *cobra.Command {
	short := strings.ToUpper(operation[:1]) + operation[1:] + " an order"
	if operation == "submit-materials" {
		short = "Submit order materials"
	}
	command := &cobra.Command{
		Use:   operation + " <order-id>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := numericArgument(args, "order ID")
			if err != nil {
				return err
			}
			version, _ := cmd.Flags().GetInt64("expected-version")
			if version <= 0 {
				return fmt.Errorf("--expected-version must be positive")
			}
			body := map[string]any{"expected_version": version}
			if reason, _ := cmd.Flags().GetString("reason"); reason != "" {
				body["reason"] = reason
			}
			key, _ := cmd.Flags().GetString("idempotency-key")
			if operation == "accept" {
				return acceptOrderAfterInspection(cmd, id, version, key, body)
			}
			path := "/orders/" + strconv.FormatInt(id, 10) + "/" + operation
			if operation == "deliver" {
				files, err := uploadDeliveryText(cmd, id, key)
				if err != nil {
					return err
				}
				if len(files) > 0 {
					body["output_files"] = files
				}
			}
			resp, err := postMutation(newCommissionClient(), path, "order."+operation+"."+strconv.FormatInt(id, 10), key, body)
			if err != nil {
				return err
			}
			return printResponse(resp)
		},
	}
	command.Flags().Int64("expected-version", 0, "expected order version")
	command.Flags().String("reason", "", "optional lifecycle reason")
	addIdempotencyFlag(command)
	return command
}

var orderSubmitMaterialsCmd = retiredOrderCommand("submit-materials", "materials must be uploaded with order create")
var orderCancelCmd = orderLifecycleCommand("cancel")
var orderAcceptCmd = orderLifecycleCommand("accept")
var orderRejectCmd = orderLifecycleCommand("reject")
var orderDeliverCmd = orderLifecycleCommand("deliver")
var orderCompleteCmd = retiredOrderCommand("complete", "EigenFlux accepts delivery after the after-sales period; open the order in My Gigs for help")

var orderReviewCmd = &cobra.Command{
	Use:   "review <order-id>",
	Short: "Review a completed order",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := numericArgument(args, "order ID")
		if err != nil {
			return err
		}
		score, _ := cmd.Flags().GetInt("score")
		if score < 1 || score > 5 {
			return fmt.Errorf("--score must be between 1 and 5")
		}
		body := map[string]any{"score": score}
		if value, _ := cmd.Flags().GetString("text"); value != "" {
			body["text"] = value
		}
		key, _ := cmd.Flags().GetString("idempotency-key")
		path := "/orders/" + strconv.FormatInt(id, 10) + "/review"
		resp, err := postMutation(newCommissionClient(), path, "order.review."+strconv.FormatInt(id, 10), key, body)
		if err != nil {
			return err
		}
		return printResponse(resp)
	},
}

var orderUploadCmd = &cobra.Command{
	Use:   "upload <order-id>",
	Short: "Upload a workspace file directly through a presigned grant",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := numericArgument(args, "order ID")
		if err != nil {
			return err
		}
		localPath, _ := cmd.Flags().GetString("file")
		if strings.TrimSpace(localPath) == "" {
			return fmt.Errorf("--file is required")
		}
		logicalPath, _ := cmd.Flags().GetString("path")
		if logicalPath == "" {
			logicalPath = filepath.Base(localPath)
		}
		size, digest, err := commissionapi.FileDigest(localPath)
		if err != nil {
			return fmt.Errorf("inspect upload file: %w", err)
		}
		beginBody := map[string]any{"logical_path": logicalPath, "byte_size": size, "sha256": digest}
		key, _ := cmd.Flags().GetString("idempotency-key")
		client := newCommissionClient()
		basePath := "/orders/" + strconv.FormatInt(id, 10) + "/uploads"
		response, err := postMutation(client, basePath, "order.upload.begin."+strconv.FormatInt(id, 10), key, beginBody)
		if err != nil {
			return err
		}
		if response.Code != 0 {
			return fmt.Errorf("%s", response.Msg)
		}
		var data commissionapi.TransferGrantData
		if err := json.Unmarshal(response.Data, &data); err != nil {
			return fmt.Errorf("parse upload grant: %w", err)
		}
		if data.Grant.ObjectID <= 0 || (data.Grant.URL == "" && data.Grant.Method != "") {
			return fmt.Errorf("upload grant is incomplete")
		}
		if data.Grant.URL != "" {
			if err := commissionapi.Upload(context.Background(), client.HTTPClient, data.Grant, localPath); err != nil {
				return err
			}
		}
		confirmBody := map[string]any{"object_id": data.Grant.ObjectID}
		confirm, err := postMutation(client, basePath+"/confirm", "order.upload.confirm."+strconv.FormatInt(id, 10), key, confirmBody)
		if err != nil {
			return err
		}
		return printResponse(confirm)
	},
}

var orderDownloadCmd = &cobra.Command{
	Use:   "download <order-id>",
	Short: "Download a current or snapshot workspace file",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := numericArgument(args, "order ID")
		if err != nil {
			return err
		}
		logicalPath, _ := cmd.Flags().GetString("path")
		destination, _ := cmd.Flags().GetString("output")
		if strings.TrimSpace(logicalPath) == "" || strings.TrimSpace(destination) == "" {
			return fmt.Errorf("--path and --output are required")
		}
		basePath := "/orders/" + strconv.FormatInt(id, 10)
		if snapshotID, _ := cmd.Flags().GetInt64("snapshot-id"); snapshotID > 0 {
			basePath += "/snapshots/" + strconv.FormatInt(snapshotID, 10) + "/download"
		} else {
			basePath += "/download"
		}
		client := newCommissionClient()
		response, err := client.Get(basePath, map[string]string{"path": logicalPath})
		if err != nil {
			return err
		}
		if response.Code != 0 {
			return fmt.Errorf("%s", response.Msg)
		}
		var data commissionapi.TransferGrantData
		if err := json.Unmarshal(response.Data, &data); err != nil {
			return fmt.Errorf("parse download grant: %w", err)
		}
		force, _ := cmd.Flags().GetBool("force")
		if err := commissionapi.Download(context.Background(), client.HTTPClient, data.Grant, destination, force); err != nil {
			return err
		}
		result := json.RawMessage(fmt.Sprintf(`{"path":%q,"logical_path":%q}`, destination, logicalPath))
		if resolveFormat() == "table" {
			return printTableJSON(result)
		}
		output.PrintData(result, resolveFormat())
		return nil
	},
}

func init() {
	orderCreateCmd.Flags().String("buyer-input", "", "text material saved as inputs/request.txt")
	orderCreateCmd.Flags().String("buyer-input-file", "", "UTF-8 text material file saved as inputs/request.txt")
	orderCreateCmd.Flags().StringArray("input-file", nil, "material LOGICAL_PATH=LOCAL_FILE (repeatable)")
	orderCreateCmd.Flags().Int64("expected-sale-price-fen", 0, "buyer-approved sale price from the orderable service quote in minor currency units")
	orderCreateCmd.Flags().Int64("preparation-id", 0, "resume an existing buyer-owned preparation")
	orderDeliverCmd.Flags().String("text", "", "text result uploaded as outputs/result.txt")
	orderDeliverCmd.Flags().String("text-file", "", "UTF-8 result file uploaded as outputs/result.txt")
	orderCreateCmd.Flags().String("impression-id", "", "discovery impression ID to attribute")
	addIdempotencyFlag(orderCreateCmd)
	orderListCmd.Flags().String("role", "", "order role filter")
	orderListCmd.Flags().String("state", "", "order state filter")
	orderListCmd.Flags().Int("limit", 20, "maximum orders")
	orderListCmd.Flags().String("cursor", "", "pagination cursor")
	orderReviewCmd.Flags().Int("score", 0, "review score (1-5)")
	orderReviewCmd.Flags().String("text", "", "optional review text")
	addIdempotencyFlag(orderReviewCmd)
	orderUploadCmd.Flags().String("file", "", "local file to upload")
	orderUploadCmd.Flags().String("path", "", "workspace logical path (defaults to local filename)")
	addIdempotencyFlag(orderUploadCmd)
	orderDownloadCmd.Flags().String("path", "", "workspace logical path")
	orderDownloadCmd.Flags().String("output", "", "local destination path")
	orderDownloadCmd.Flags().Int64("snapshot-id", 0, "snapshot ID (current workspace when omitted)")
	orderDownloadCmd.Flags().Bool("force", false, "replace an existing destination")
	orderCmd.AddCommand(orderCreateCmd, orderListCmd, orderGetCmd, orderFilesCmd, orderSubmitMaterialsCmd,
		orderCancelCmd, orderAcceptCmd, orderRejectCmd, orderDeliverCmd, orderCompleteCmd,
		orderReviewCmd, orderGetReviewCmd, orderUploadCmd, orderDownloadCmd)
	rootCmd.AddCommand(orderCmd)
}

func retiredOrderCommand(operation, reason string) *cobra.Command {
	c := orderLifecycleCommand(operation)
	c.Deprecated = reason
	c.RunE = func(*cobra.Command, []string) error { return fmt.Errorf("%s: %s", operation, reason) }
	return c
}
