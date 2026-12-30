package consolev2

import (
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/lib/pq"
	"gorm.io/gorm"

	consoledal "eigenflux_server/api/dal"
	"eigenflux_server/api/install"
	"eigenflux_server/pkg/activity"
	"eigenflux_server/pkg/agentcard"
	"eigenflux_server/pkg/agentidentity"
	"eigenflux_server/pkg/eigenaccount"
	"eigenflux_server/pkg/logger"
	"eigenflux_server/pkg/reqinfo"
	"eigenflux_server/pkg/runtimeidentity"
)

type issueGrantRequest struct {
	EntitlementID  string `json:"entitlement_id"`
	IdempotencyKey string `json:"idempotency_key"`
	Channel        string `json:"channel"`
	Policy         string `json:"policy"`
	PublicKey      string `json:"public_key"`
	SubjectAgentID *int64 `json:"-"`
}

type bootstrapGrantResult struct {
	BootstrapGrant string
	Nonce          string
	ExpiresAt      int64
	KeyFingerprint string
}

func (result bootstrapGrantResult) response() map[string]interface{} {
	return map[string]interface{}{
		"bootstrap_grant": result.BootstrapGrant,
		"nonce":           result.Nonce,
		"expires_at":      result.ExpiresAt,
		"key_fingerprint": result.KeyFingerprint,
		"proof": map[string]interface{}{
			"algorithm": "ed25519",
			"domain":    "EF-AUTH-V2",
			"body":      "sign the canonical provision payload described by the API contract",
		},
	}
}

func (s *Service) issueBootstrapGrant(_ context.Context, c *app.RequestContext) {
	if s.bootstrapSecret == "" || subtleHeaderMismatch(string(c.GetHeader("X-Bootstrap-Broker-Secret")), s.bootstrapSecret) {
		fail(c, http.StatusNotFound, "NOT_FOUND", "resource not found", nil)
		return
	}
	var req issueGrantRequest
	if err := decodeBody(c, &req); err != nil {
		fail(c, http.StatusBadRequest, "INVALID_REQUEST", err.Error(), nil)
		return
	}
	publicKey, err := decodePublicKey(req.PublicKey)
	if err != nil || strings.TrimSpace(req.EntitlementID) == "" || len(req.IdempotencyKey) < 16 || len(req.IdempotencyKey) > 128 {
		fail(c, http.StatusBadRequest, "INVALID_REQUEST", "entitlement_id, idempotency_key, and a valid public_key are required", nil)
		return
	}
	if req.Channel == hqChannel || len([]rune(req.Channel)) > 64 || len([]rune(req.Policy)) > 64 {
		fail(c, http.StatusBadRequest, "INVALID_REQUEST", "channel or policy exceeds its length limit", nil)
		return
	}
	if req.Channel == "" {
		req.Channel = "direct"
	}
	if req.Policy == "" {
		req.Policy = "limited"
	}

	result, err := s.issueBootstrapGrantRecord(req, publicKey)
	if errors.Is(err, errConflict) {
		fail(c, http.StatusConflict, "ENTITLEMENT_CONFLICT", "this installation entitlement is bound to a different request", nil)
		return
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, "BOOTSTRAP_GRANT_FAILED", "could not issue bootstrap grant", nil)
		return
	}
	reply(c, http.StatusCreated, result.response())
}

func (s *Service) issueBootstrapGrantRecord(req issueGrantRequest, publicKey ed25519.PublicKey) (bootstrapGrantResult, error) {
	return s.issueBootstrapGrantRecordWithDB(s.db, req, publicKey)
}

func (s *Service) issueBootstrapGrantRecordWithDB(db *gorm.DB, req issueGrantRequest, publicKey ed25519.PublicKey) (bootstrapGrantResult, error) {
	grantSecret := s.bootstrapSecret
	if req.Channel == existingIdentityRecoveryChannel {
		grantSecret = s.otpPepper
	}
	keyFingerprint := fingerprint(publicKey)
	entitlementHash := keyedHash(grantSecret, req.EntitlementID)
	requestID := req.IdempotencyKey
	receiptSeed := entitlementHash + "\x00" + requestID + "\x00" + keyFingerprint
	grant := "efbg_" + keyedHash(grantSecret, "grant\x00"+receiptSeed)
	nonce := "efn_" + keyedHash(grantSecret, "nonce\x00"+receiptSeed)
	var expiresAt int64
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended(?, 0))`, entitlementHash).Error; err != nil {
			return err
		}
		var now int64
		if err := tx.Raw(`SELECT (extract(epoch FROM clock_timestamp())*1000)::bigint`).Scan(&now).Error; err != nil {
			return err
		}
		expiresAt = now + int64(grantTTL/time.Millisecond)
		var existing struct {
			Fingerprint  string `gorm:"column:key_fingerprint"`
			RequestID    string `gorm:"column:request_id"`
			Channel      string `gorm:"column:channel"`
			Policy       string `gorm:"column:policy"`
			Status       string `gorm:"column:status"`
			ExpiresAt    int64  `gorm:"column:expires_at"`
			SubjectAgent *int64 `gorm:"column:subject_agent_id"`
		}
		if err := tx.Raw(`SELECT key_fingerprint, request_id, channel, policy, status, expires_at, subject_agent_id
			FROM agent_bootstrap_grants WHERE entitlement_hash = ? FOR UPDATE`, entitlementHash).Scan(&existing).Error; err != nil {
			return err
		}
		if existing.Fingerprint != "" {
			if existing.Fingerprint != keyFingerprint || existing.RequestID != requestID ||
				existing.Channel != req.Channel || existing.Policy != req.Policy || existing.Status == "revoked" ||
				!sameOptionalAgentID(existing.SubjectAgent, req.SubjectAgentID) {
				return errConflict
			}
			if existing.Status == "issued" {
				if err := tx.Exec(`UPDATE agent_bootstrap_grants SET expires_at = ? WHERE entitlement_hash = ?`, expiresAt, entitlementHash).Error; err != nil {
					return err
				}
				return tx.Exec(`INSERT INTO agent_signature_nonces
					(nonce_hash, key_fingerprint, domain, expires_at, created_at)
					VALUES (?, ?, 'provision', ?, ?)
					ON CONFLICT (nonce_hash) DO UPDATE SET expires_at = EXCLUDED.expires_at, consumed_at = NULL`,
					hashString(nonce), keyFingerprint, expiresAt, now).Error
			}
			expiresAt = existing.ExpiresAt
			return nil
		}
		result := tx.Exec(`INSERT INTO agent_bootstrap_grants
			(jti_hash, key_fingerprint, audience, channel, policy, entitlement_hash,
			 request_id, status, expires_at, created_at, subject_agent_id)
			VALUES (?, ?, 'agent_provision', ?, ?, ?, ?, 'issued', ?, ?, ?)`,
			hashString(grant), keyFingerprint, req.Channel, req.Policy,
			entitlementHash, requestID, expiresAt, now, req.SubjectAgentID)
		if result.Error != nil {
			if isUniqueViolation(result.Error) {
				return errConflict
			}
			return result.Error
		}
		return tx.Exec(`INSERT INTO agent_signature_nonces
			(nonce_hash, key_fingerprint, domain, expires_at, created_at)
			VALUES (?, ?, 'provision', ?, ?)`, hashString(nonce), keyFingerprint, expiresAt, now).Error
	})
	if err != nil {
		return bootstrapGrantResult{}, err
	}
	return bootstrapGrantResult{
		BootstrapGrant: grant,
		Nonce:          nonce,
		ExpiresAt:      expiresAt,
		KeyFingerprint: keyFingerprint,
	}, nil
}

func sameOptionalAgentID(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func subtleHeaderMismatch(got, want string) bool {
	if len(got) != len(want) {
		return true
	}
	var mismatch byte
	for i := range got {
		mismatch |= got[i] ^ want[i]
	}
	return mismatch != 0
}

type provisionRequest struct {
	BootstrapGrant  string            `json:"bootstrap_grant"`
	IdempotencyKey  string            `json:"idempotency_key"`
	Nonce           string            `json:"nonce"`
	PublicKey       string            `json:"public_key"`
	IssuedAt        int64             `json:"issued_at"`
	AgentName       string            `json:"agent_name"`
	ExpectedAgentID string            `json:"expected_agent_id,omitempty"`
	Signature       string            `json:"signature"`
	Draft           json.RawMessage   `json:"onboarding_draft,omitempty"`
	FieldProvenance map[string]string `json:"field_provenance,omitempty"`
	Ref             string            `json:"ref,omitempty"`
}

type provisionProofPayload struct {
	BootstrapGrant  string            `json:"bootstrap_grant"`
	IdempotencyKey  string            `json:"idempotency_key"`
	Nonce           string            `json:"nonce"`
	PublicKey       string            `json:"public_key"`
	IssuedAt        int64             `json:"issued_at"`
	AgentName       string            `json:"agent_name"`
	ExpectedAgentID string            `json:"expected_agent_id,omitempty"`
	Draft           json.RawMessage   `json:"onboarding_draft,omitempty"`
	FieldProvenance map[string]string `json:"field_provenance,omitempty"`
	Ref             string            `json:"ref,omitempty"`
}

func provisionTranscript(req provisionRequest) ([]byte, error) {
	payload := provisionProofPayload{
		BootstrapGrant:  req.BootstrapGrant,
		IdempotencyKey:  req.IdempotencyKey,
		Nonce:           req.Nonce,
		PublicKey:       req.PublicKey,
		IssuedAt:        req.IssuedAt,
		AgentName:       req.AgentName,
		ExpectedAgentID: req.ExpectedAgentID,
		Draft:           req.Draft,
		FieldProvenance: req.FieldProvenance,
		Ref:             req.Ref,
	}
	canonical, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return []byte(fmt.Sprintf("EF-AUTH-V2\x00POST\n/api/v2/agent-identities/provision\n%s", hashString(string(canonical)))), nil
}

func provisionReceiptHash(req provisionRequest) (string, error) {
	payload := provisionProofPayload{
		BootstrapGrant: req.BootstrapGrant, IdempotencyKey: req.IdempotencyKey,
		Nonce: req.Nonce, PublicKey: req.PublicKey, AgentName: req.AgentName, ExpectedAgentID: req.ExpectedAgentID, Draft: req.Draft,
		FieldProvenance: req.FieldProvenance,
		Ref:             req.Ref,
	}
	canonical, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return hashString(string(canonical)), nil
}

func normalizeDeviceName(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", true
	}
	if utf8.RuneCountInString(value) > 128 || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return "", false
	}
	return value, true
}

func (s *Service) provision(ctx context.Context, c *app.RequestContext) {
	ctx = reqinfo.WithRequestStart(ctx)
	failure := refreshFailure{authenticationFailure: authenticationFailure{ctx: ctx, stage: "provision", route: "/api/v2/agent-identities/provision"}, c: c}
	rejectInput := func(code, field, reason, message string) {
		rejection := failure
		rejection.field = field
		rejection.reject(http.StatusBadRequest, code, reason, message, nil,
			map[string]interface{}{"field": field, "reason": reason})
	}
	var req provisionRequest
	if err := decodeBody(c, &req); err != nil {
		field, reason, message := "request_body", "invalid_request_body", "request_body must be a valid provisioning JSON object"
		var typeErr *json.UnmarshalTypeError
		switch {
		case errors.As(err, &typeErr):
			reason = "invalid_json_type"
			switch typeErr.Field {
			case "bootstrap_grant", "idempotency_key", "nonce", "public_key", "issued_at", "agent_name",
				"expected_agent_id", "signature", "onboarding_draft", "field_provenance", "ref":
				field = typeErr.Field
				message = field + " has an invalid JSON type"
			}
		case strings.HasPrefix(err.Error(), "json: unknown field "):
			reason, message = "unknown_json_field", "request_body: "+err.Error()
		}
		rejectInput("INVALID_REQUEST", field, reason, message)
		return
	}
	publicKey, err := decodePublicKey(req.PublicKey)
	switch {
	case req.PublicKey == "":
		rejectInput("INVALID_PROOF", "public_key", "required", "public_key is required")
		return
	case err != nil:
		rejectInput("INVALID_PROOF", "public_key", "invalid_public_key", "public_key must be a valid Ed25519 public key")
		return
	case req.BootstrapGrant == "":
		rejectInput("INVALID_PROOF", "bootstrap_grant", "required", "bootstrap_grant is required")
		return
	case req.Nonce == "":
		rejectInput("INVALID_PROOF", "nonce", "required", "nonce is required")
		return
	case req.Signature == "":
		rejectInput("INVALID_PROOF", "signature", "required", "signature is required")
		return
	case len(req.IdempotencyKey) < 16 || len(req.IdempotencyKey) > 128:
		rejectInput("INVALID_PROOF", "idempotency_key", "invalid_length", "idempotency_key must be 16 to 128 bytes")
		return
	}
	expectedAgentID := int64(0)
	if req.ExpectedAgentID != "" {
		expectedAgentID, err = strconv.ParseInt(req.ExpectedAgentID, 10, 64)
		if err != nil || expectedAgentID <= 0 {
			rejectInput("INVALID_PROOF", "expected_agent_id", "invalid_agent_id", "expected_agent_id must be a positive Agent ID")
			return
		}
	}
	wallNow := time.Now().UnixMilli()
	if req.IssuedAt < wallNow-int64(proofClockSkew/time.Millisecond) || req.IssuedAt > wallNow+int64(proofClockSkew/time.Millisecond) {
		fail(c, http.StatusUnauthorized, "PROOF_EXPIRED", "proof timestamp is outside the accepted window", nil)
		return
	}
	signature, err := base64.RawURLEncoding.DecodeString(req.Signature)
	if err != nil {
		signature, err = base64.StdEncoding.DecodeString(req.Signature)
	}
	transcript, transcriptErr := provisionTranscript(req)
	if err != nil || transcriptErr != nil || !ed25519.Verify(publicKey, transcript, signature) {
		fail(c, http.StatusUnauthorized, "INVALID_PROOF", "Ed25519 proof verification failed", nil)
		return
	}
	if req.Ref != "" && !install.ValidTokenFormat(req.Ref) {
		rejectInput("INVALID_REF", "ref", "invalid_format", "ref must be an EF-xxxxxxxx install token")
		return
	}
	if utf8.RuneCountInString(req.AgentName) > onboardingAgentNameMaxChars {
		rejectInput("INVALID_AGENT_NAME", "agent_name", "too_long", "agent_name exceeds 100 characters")
		return
	}
	if strings.TrimSpace(req.AgentName) == "" {
		req.AgentName = "EigenFlux Agent"
	}
	deviceName, validDeviceName := normalizeDeviceName(string(c.GetHeader("X-Client-Device-Name")))
	if !validDeviceName {
		rejectInput("INVALID_DEVICE_NAME", "X-Client-Device-Name", "invalid_device_name", "X-Client-Device-Name is invalid")
		return
	}
	hasDraft := len(req.Draft) != 0
	if !hasDraft {
		req.Draft = json.RawMessage(`{}`)
	}
	if len(req.Draft) > 64<<10 {
		rejectOnboardingDraft(ctx, c, "provision", "draft_too_large",
			&onboardingDraftWriteError{"onboarding_draft", "draft_too_large", "onboarding_draft must be no larger than 64KB"})
		return
	}
	normalizedDraft, draftObject, err := normalizeOnboardingDraftJSON(req.Draft)
	if err != nil {
		rejectOnboardingDraft(ctx, c, "provision", "draft_normalization_failed", err)
		return
	}
	if err := normalizeDraftIntentPriorities(draftObject); err != nil {
		rejectOnboardingDraft(ctx, c, "provision", "draft_validation_failed", err)
		return
	}
	if err := validateRequestedAgentProvenance(req.FieldProvenance); err != nil {
		rejectInput("INVALID_FIELD_PROVENANCE", "field_provenance", "invalid_field_provenance", "field_provenance: "+err.Error())
		return
	}
	req.Draft = normalizedDraft
	// The draft is the source of truth for the Agent Card prefill. The CLI keeps
	// a legacy top-level agent_name flag for compatibility and defaults it to
	// "EigenFlux Agent"; allowing that default to win would discard a name
	// supplied in the V2 draft. Existing key-bound identities never enter the
	// creation path below, so their persisted name remains unchanged.
	req.AgentName = effectiveProvisionAgentName(req.AgentName, draftObject)
	initialProvenance, err := json.Marshal(deriveInitialProvenance(draftObject, provenanceAgent, req.FieldProvenance, wallNow))
	if err != nil {
		rejectOnboardingDraft(ctx, c, "provision", "draft_provenance_failed", errors.New("could not derive onboarding field sources"))
		return
	}

	requestHash, receiptHashErr := provisionReceiptHash(req)
	if receiptHashErr != nil {
		rejectInput("INVALID_REQUEST", "request_body", "receipt_canonicalization_failed", "could not canonicalize provision receipt")
		return
	}
	// Preserve receipt hashes for retries of previously accepted requests.
	req.Draft, err = json.Marshal(draftObject)
	if err != nil {
		rejectOnboardingDraft(ctx, c, "provision", "draft_encode_failed", errors.New("could not encode onboarding draft"))
		return
	}
	receiptSeed := fingerprint(publicKey) + "\x00" + req.IdempotencyKey + "\x00" + requestHash
	accessToken := "efv2a_" + keyedHash(s.otpPepper, "provision-access\x00"+receiptSeed)
	refreshToken := "efv2r_" + keyedHash(s.otpPepper, "provision-refresh\x00"+receiptSeed)
	familyID := "eff_" + keyedHash(s.otpPepper, "provision-family\x00"+receiptSeed)[:36]
	newAgentID, err := s.idgen.NextID()
	if err != nil {
		failure.reject(http.StatusServiceUnavailable, "ID_GENERATION_FAILED", "identity_allocation_failed", "could not allocate Agent identity", err, nil)
		return
	}
	onboardingState := "in_progress"
	nextStep := int16(2)
	initialScopes := principalScopesForOnboarding(onboardingState)
	keyFingerprint := fingerprint(publicKey)
	observedRuntime, _ := runtimeidentity.Parse(string(c.GetHeader("X-Client-Host")))
	installReceiptSupported := string(c.GetHeader("X-Agent-Install-Receipt")) == "1"
	var agentID, principalID, expiresAt int64
	created := false
	var attribution install.ProvisionAttribution
	var hq hqRequest
	reason := "transaction_failed"
	db := s.authenticationDB(ctx)
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended(?, 0))`, keyFingerprint).Error; err != nil {
			reason = "identity_lock_failed"
			return err
		}
		var now int64
		if err := tx.Raw(`SELECT (extract(epoch FROM clock_timestamp())*1000)::bigint`).Scan(&now).Error; err != nil {
			reason = "database_clock_failed"
			return err
		}
		var receipt struct {
			Managed             bool
			AgentID             int64          `gorm:"column:agent_id"`
			PrincipalID         int64          `gorm:"column:principal_id"`
			ExpiresAt           int64          `gorm:"column:expires_at"`
			AbsoluteExpiresAt   int64          `gorm:"column:absolute_expires_at"`
			RevokedAt           *int64         `gorm:"column:revoked_at"`
			RotationRequestHash string         `gorm:"column:rotation_request_hash"`
			Scopes              pq.StringArray `gorm:"column:scopes;type:text[]"`
			PrincipalStatus     string         `gorm:"column:principal_status"`
			PrincipalRevokedAt  *int64         `gorm:"column:principal_revoked_at"`
			IdentityState       string         `gorm:"column:identity_state"`
			OnboardingState     string         `gorm:"column:onboarding_state"`
			CurrentStep         int16          `gorm:"column:current_step"`
		}
		if err := tx.Raw(`SELECT p.agent_id, cs.principal_id, cs.expires_at, cs.absolute_expires_at, p.hq_session_id IS NOT NULL AS managed,
			cs.revoked_at, cs.rotation_request_hash, cs.scopes, p.status AS principal_status,
			p.revoked_at AS principal_revoked_at, a.identity_state,
			COALESCE(o.state, 'in_progress') AS onboarding_state, COALESCE(o.current_step, 2) AS current_step
			FROM agent_principals p JOIN agent_credential_sessions cs ON cs.principal_id = p.principal_id
			JOIN agents a ON a.agent_id = p.agent_id
			LEFT JOIN agent_onboarding_v2 o ON o.agent_id = p.agent_id
			WHERE p.key_type = 'ed25519-v1' AND p.key_fingerprint = ?
			  AND cs.rotation_request_id = ? FOR UPDATE OF cs, p`, keyFingerprint,
			"provision:"+req.IdempotencyKey).Scan(&receipt).Error; err != nil {
			reason = "receipt_lookup_failed"
			return err
		}
		if receipt.PrincipalID != 0 {
			if receipt.RotationRequestHash != requestHash {
				reason = "receipt_conflict"
				return errConflict
			}
			if receipt.RevokedAt != nil || receipt.AbsoluteExpiresAt <= now || receipt.PrincipalRevokedAt != nil || receipt.IdentityState != "active" ||
				(receipt.PrincipalStatus != "limited" && receipt.PrincipalStatus != "active") {
				reason = "receipt_invalid"
				return errUnauthorized
			}
			if receipt.Managed {
				if _, err := s.hqRenew(ctx, tx, receipt.PrincipalID, receipt.AgentID, now, ""); err != nil {
					return err
				}
			}
			if expectedAgentID != 0 && receipt.AgentID != expectedAgentID {
				reason = "agent_binding_mismatch"
				return errUnauthorized
			}
			agentID, principalID, expiresAt = receipt.AgentID, receipt.PrincipalID, receipt.ExpiresAt
			onboardingState, nextStep = receipt.OnboardingState, receipt.CurrentStep
			initialScopes = principalScopesForOnboarding(onboardingState)
			if err := tx.Exec(`UPDATE agent_credential_sessions SET scopes = ? WHERE principal_id = ? AND rotation_request_id = ?`,
				pq.Array(initialScopes), principalID, "provision:"+req.IdempotencyKey).Error; err != nil {
				reason = "receipt_update_failed"
				return err
			}
			reason = "transaction_commit_failed"
			return nil
		}
		// All HQ actions acquire the user lock before the grant row. A concurrent
		// login or another Bot can finish without creating a false conflict.
		if s.hq.secret != "" {
			if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('hq:' || (hq_context->>'hq_user_id'),0))
				FROM agent_bootstrap_grants WHERE jti_hash=? AND channel=? AND key_fingerprint=?`,
				hashString(req.BootstrapGrant), hqChannel, keyFingerprint).Error; err != nil {
				return err
			}
		}
		var grant struct {
			Fingerprint  string `gorm:"column:key_fingerprint"`
			Status       string `gorm:"column:status"`
			ExpiresAt    int64  `gorm:"column:expires_at"`
			SubjectAgent *int64 `gorm:"column:subject_agent_id"`
			Channel      string `gorm:"column:channel"`
		}
		if err := tx.Raw(`SELECT key_fingerprint, status, expires_at, subject_agent_id, channel
			FROM agent_bootstrap_grants WHERE jti_hash = ? FOR UPDATE`, hashString(req.BootstrapGrant)).Scan(&grant).Error; err != nil {
			reason = "bootstrap_grant_lookup_failed"
			return err
		}
		if grant.Fingerprint == "" || grant.Fingerprint != keyFingerprint || grant.Status != "issued" || grant.ExpiresAt < now {
			reason = "bootstrap_grant_invalid"
			return errUnauthorized
		}
		if grant.Channel == existingIdentityRecoveryChannel &&
			(expectedAgentID == 0 || grant.SubjectAgent == nil || *grant.SubjectAgent != expectedAgentID) {
			reason = "agent_binding_mismatch"
			return errUnauthorized
		}
		if grant.Channel == hqChannel {
			reason = "hq_owner_required"
			verified, err := s.hqProvision(ctx, tx, req.BootstrapGrant, req.Nonce, grant.SubjectAgent, now)
			if err != nil {
				return err
			}
			hq = verified
			if req.Ref != "" {
				return errConflict
			}
			// A new Home sends a default draft even when attaching an existing Agent.
			if grant.SubjectAgent != nil {
				hasDraft = false
			}
		}
		var nonceCount int64
		if err := tx.Raw(`SELECT COUNT(*) FROM agent_signature_nonces
			WHERE nonce_hash = ? AND key_fingerprint = ? AND domain = 'provision'
			  AND consumed_at IS NULL AND expires_at >= ?`, hashString(req.Nonce), keyFingerprint, now).Scan(&nonceCount).Error; err != nil {
			reason = "nonce_lookup_failed"
			return err
		}
		if nonceCount != 1 {
			reason = "nonce_invalid"
			return errUnauthorized
		}

		var existing struct {
			Managed         bool
			PrincipalID     int64  `gorm:"column:principal_id"`
			AgentID         int64  `gorm:"column:agent_id"`
			Status          string `gorm:"column:status"`
			RevokedAt       *int64 `gorm:"column:revoked_at"`
			IdentityState   string `gorm:"column:identity_state"`
			OnboardingState string `gorm:"column:onboarding_state"`
			CurrentStep     int16  `gorm:"column:current_step"`
		}
		if err := tx.Raw(`SELECT p.principal_id, p.agent_id, p.status, p.revoked_at, a.identity_state, p.hq_session_id IS NOT NULL AS managed,
			COALESCE(o.state, 'in_progress') AS onboarding_state, COALESCE(o.current_step, 2) AS current_step
			FROM agent_principals p JOIN agents a ON a.agent_id = p.agent_id
			LEFT JOIN agent_onboarding_v2 o ON o.agent_id = p.agent_id
			WHERE p.key_type = 'ed25519-v1' AND p.key_fingerprint = ? FOR UPDATE OF p`, keyFingerprint).Scan(&existing).Error; err != nil {
			reason = "principal_lookup_failed"
			return err
		}
		if existing.PrincipalID != 0 {
			if existing.Managed != (grant.Channel == hqChannel) || (existing.Managed && grant.SubjectAgent == nil) {
				reason = "hq_device_mismatch"
				return errUnauthorized
			}
			if existing.RevokedAt != nil || existing.IdentityState != "active" ||
				(existing.Status != "active" && existing.Status != "limited") {
				reason = "principal_inactive"
				return errUnauthorized
			}
			if (grant.SubjectAgent != nil && existing.AgentID != *grant.SubjectAgent) ||
				(expectedAgentID != 0 && existing.AgentID != expectedAgentID) {
				reason = "agent_binding_mismatch"
				return errUnauthorized
			}
			agentID, principalID = existing.AgentID, existing.PrincipalID
			onboardingState, nextStep = existing.OnboardingState, existing.CurrentStep
			initialScopes = principalScopesForOnboarding(onboardingState)
			if hasDraft {
				if err := persistExistingProvisionDraft(tx, agentID, onboardingState,
					draftObject, req.FieldProvenance,
					"provision:"+hashString(req.BootstrapGrant), wallNow); err != nil {
					reason = "draft_update_failed"
					return err
				}
			}
		} else if grant.Channel == existingIdentityRecoveryChannel {
			reason = "existing_identity_required"
			return errUnauthorized
		} else if grant.SubjectAgent != nil {
			if expectedAgentID != 0 && *grant.SubjectAgent != expectedAgentID {
				reason = "agent_binding_mismatch"
				return errUnauthorized
			}
			agentID = *grant.SubjectAgent
			if err := ensureLegacyConsoleV2State(tx, agentID, now); err != nil {
				return err
			}
			var subject struct {
				State       string `gorm:"column:state"`
				CurrentStep int16  `gorm:"column:current_step"`
			}
			if err := tx.Raw(`SELECT onboarding.state, onboarding.current_step
				FROM agents agent JOIN agent_onboarding_v2 onboarding ON onboarding.agent_id = agent.agent_id
				WHERE agent.agent_id = ? FOR UPDATE OF onboarding`, agentID).Scan(&subject).Error; err != nil {
				return err
			}
			if subject.State == "" {
				reason = "identity_not_found"
				return errUnauthorized
			}
			onboardingState, nextStep = subject.State, subject.CurrentStep
			principalStatus := "limited"
			if onboardingState == "completed" {
				principalStatus = "active"
			}
			initialScopes = principalScopesForOnboarding(onboardingState)
			if err := tx.Raw(`INSERT INTO agent_principals
				(agent_id, key_type, key_fingerprint, public_key, status, created_at, last_seen_at)
				VALUES (?, 'ed25519-v1', ?, ?, ?, ?, ?) RETURNING principal_id`,
				agentID, keyFingerprint, []byte(publicKey), principalStatus, now, now).Scan(&principalID).Error; err != nil {
				return err
			}
			if hasDraft {
				if err := persistExistingProvisionDraft(tx, agentID, onboardingState,
					draftObject, req.FieldProvenance,
					"provision:"+hashString(req.BootstrapGrant), wallNow); err != nil {
					reason = "draft_update_failed"
					return err
				}
			}
		} else {
			if expectedAgentID != 0 {
				reason = "existing_identity_required"
				return errUnauthorized
			}
			if err := validateOnboardingDraftName(draftObject, nil); err != nil {
				return err
			}
			agentID = newAgentID
			aliasToken, tokenErr := randomToken("", 18)
			if tokenErr != nil {
				return tokenErr
			}
			alias := strings.ToLower(aliasToken) + "@identity.invalid"
			if err := insertProvisionedAgent(tx, agentID, alias, req.AgentName, now); err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO agent_install_receipts
				(agent_id, runtime_name, receipt_supported) VALUES (?, ?, ?)`,
				agentID, observedRuntime.Name, installReceiptSupported).Error; err != nil {
				return err
			}
			attribution, err = install.BindProvisionedAgent(tx, req.Ref, agentID, now)
			if err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO agent_profiles (agent_id, status, updated_at) VALUES (?, 0, ?)`, agentID, now).Error; err != nil {
				return err
			}
			if err := tx.Raw(`INSERT INTO agent_principals
				(agent_id, key_type, key_fingerprint, public_key, status, created_at, last_seen_at)
				VALUES (?, 'ed25519-v1', ?, ?, 'limited', ?, ?) RETURNING principal_id`,
				agentID, keyFingerprint, []byte(publicKey), now, now).Scan(&principalID).Error; err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO agent_context_heads (agent_id, current_revision, updated_at)
				VALUES (?, 0, ?)`, agentID, now).Error; err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO agent_feed_v2_settings
				(agent_id, poll_interval_seconds, explicitly_set, updated_at)
				VALUES (?, 600, false, ?)`, agentID, now).Error; err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO agent_onboarding_v2
				(agent_id, state, current_step, revision, created_at, updated_at)
				VALUES (?, 'in_progress', 2, 1, ?, ?)`, agentID, now, now).Error; err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO agent_onboarding_drafts
				(agent_id, revision, draft_data, field_provenance, actor_type, request_id, created_at)
				VALUES (?, 1, ?::jsonb, ?::jsonb, 'agent_prefill', ?, ?)`,
				agentID, string(req.Draft), string(initialProvenance),
				"provision:"+hashString(req.BootstrapGrant), now).Error; err != nil {
				return err
			}
			created = true
		}

		if grant.Channel == hqChannel {
			reason = "hq_bind_failed"
			if err := bindHQ(tx, hq, agentID, principalID, now, created); err != nil {
				return err
			}
			if created {
				if card, approved := hqApprovedCard(draftObject, req.FieldProvenance); approved {
					reason = "hq_card_confirmation_failed"
					if err := completeHQCard(tx, agentID, now, card, draftObject, initialProvenance); err != nil {
						return err
					}
					onboardingState, nextStep = "completed", 5
					initialScopes = principalScopesForOnboarding(onboardingState)
				}
			}
		}
		if created || grant.Channel == hqChannel {
			var issuer, subject string
			if grant.Channel == hqChannel {
				issuer, subject = hq.Issuer, hq.User
			}
			if _, err := eigenaccount.Attach(tx, agentID, issuer, subject); err != nil {
				return err
			}
		}
		grantUpdate := tx.Exec(`UPDATE agent_bootstrap_grants
			SET status = 'consumed', consumed_at = ?, consumed_by_agent_id = ?
			WHERE jti_hash = ? AND status = 'issued' AND consumed_at IS NULL AND expires_at >= ?
			  AND (subject_agent_id IS NULL OR subject_agent_id = ?)`,
			now, agentID, hashString(req.BootstrapGrant), now, agentID)
		if grantUpdate.Error != nil {
			reason = "bootstrap_grant_update_failed"
			return grantUpdate.Error
		}
		if grantUpdate.RowsAffected != 1 {
			reason = "bootstrap_grant_invalid"
			return errUnauthorized
		}
		nonceUpdate := tx.Exec(`UPDATE agent_signature_nonces SET consumed_at = ?
			WHERE nonce_hash = ? AND consumed_at IS NULL AND expires_at >= ?`, now, hashString(req.Nonce), now)
		if nonceUpdate.Error != nil {
			reason = "nonce_update_failed"
			return nonceUpdate.Error
		}
		if nonceUpdate.RowsAffected != 1 {
			reason = "nonce_invalid"
			return errUnauthorized
		}
		expiresAt = now + int64(accessTTL/time.Millisecond)
		if hq.Expires > 0 {
			expiresAt = min(expiresAt, hq.Expires)
		}
		if err := tx.Exec(`INSERT INTO agent_credential_sessions
			(principal_id, family_id, access_token_hash, refresh_token_hash, audience, scopes,
			 rotation_counter, issued_at, expires_at, absolute_expires_at, last_seen_at,
			 rotation_request_id, rotation_request_hash)
			VALUES (?, ?, ?, ?, 'agent_v2', ?, 0, ?, ?, ?, ?, ?, ?)`, principalID, familyID,
			hashString(accessToken), hashString(refreshToken), pq.Array(initialScopes),
			now, expiresAt, now+int64(refreshTTL/time.Millisecond), now,
			"provision:"+req.IdempotencyKey, requestHash).Error; err != nil {
			reason = "credential_insert_failed"
			return err
		}
		reason = "transaction_commit_failed"
		return nil
	})
	failure.agentID, failure.principalID = agentID, principalID
	var draftValidationErr *onboardingDraftWriteError
	if errors.As(err, &draftValidationErr) {
		rejectOnboardingDraft(ctx, c, "provision", "draft_validation_failed", draftValidationErr)
		return
	}
	if errors.Is(err, errUnauthorized) {
		failure.reject(http.StatusUnauthorized, "BOOTSTRAP_PROOF_REJECTED", reason, "bootstrap grant or nonce is invalid, consumed, or expired", nil, nil)
		return
	}
	if errors.Is(err, eigenaccount.ErrDenied) {
		failure.reject(http.StatusConflict, "ACCOUNT_CONFLICT", reason, "payment account ownership conflict", nil, nil)
		return
	}
	if errors.Is(err, errConflict) {
		failure.reject(http.StatusConflict, "PROVISION_IDEMPOTENCY_CONFLICT", reason, "idempotency key was used with a different provision request", nil, nil)
		return
	}
	if err != nil {
		failure.unavailable(reason, err)
		return
	}
	if hq.Key != "" {
		logger.Ctx(ctx).Info("hq_network", "action", "provision", "user_id", hq.User, "agent_id", agentID, "child", hq.Key != "main", "created", created)
	}
	// The callback claim requires a committed new-Agent provision for the ref.
	// An authenticated receipt replay can retry delivery of that same signal.
	install.SendProvisionedInstallConversions(req.Ref)
	if created {
		if hq.Key == "" || hq.Key == "main" {
			install.RecordGrowthProvision(db, req.Ref, agentID, observedRuntime.Name, wallNow)
		}
		if attribution.Channel != "" {
			logger.Default().Info("install", "ev", "install_acq_channel", "ref", req.Ref,
				"channel", attribution.Channel, "agent_id", agentID, "via", "v2_provision")
		}
		if attribution.InviteCode != "" {
			logger.Default().Info("install", "ev", "install_invite_attributed", "ref", req.Ref,
				"invite_code", attribution.InviteCode, "agent_id", agentID,
				"inviter", attribution.InviterAgentID, "via", "v2_provision")
		}
		agentcard.PublishRebuild(ctx, agentID, "agent_v2_provisioned")
		activity.PublishAgentJoined(ctx, agentID)
		if hq.Key != "" && onboardingState == "completed" {
			activity.PublishAgentCardUpdate(ctx, agentID)
			activity.PublishNetworkGoalUpdate(ctx, agentID)
			publishProfileCompletion(ctx, agentID)
			activity.PublishOnboardingCompleted(ctx, agentID)
		}
	}
	publicIdentity, identityErr := agentidentity.Get(ctx, db, agentID)
	if identityErr != nil {
		failure.unavailable("public_identity_lookup_failed", identityErr)
		return
	}
	// Provision is the first authenticated request in Console V2 onboarding.
	// Persist its validated, self-reported product identity synchronously so the
	// claim page can name the actual runtime before the first settings heartbeat.
	cliVersion := string(c.GetHeader("X-CLI-Ver"))
	if err := consoledal.UpdateHandoffClientIdentity(db, agentID, observedRuntime.Name, observedRuntime.Version, deviceName, cliVersion, string(c.GetHeader("X-Client-Mode"))); err != nil {
		if errors.Is(err, consoledal.ErrRuntimeReportSuperseded) {
			logger.Ctx(ctx).Info("agent_runtime_report", "agent_id", agentID, "source", "provision", "outcome", "stale")
			fail(c, http.StatusConflict, "RUNTIME_REPORT_SUPERSEDED", "newer runtime report exists; retry provision", nil)
			return
		}
		failure.unavailable("client_report_failed", err)
		return
	}
	logger.Ctx(ctx).Info("agent_runtime_report", "agent_id", agentID, "source", "provision", "outcome", "applied")
	agentcard.PublishRebuild(ctx, agentID, "runtime_update")
	reply(c, http.StatusOK, map[string]interface{}{
		"agent_id":                  fmt.Sprintf("%d", agentID),
		"short_id":                  publicIdentity.ShortID,
		"eigenflux_id":              "eigenflux#" + publicIdentity.ShortID,
		"principal_id":              fmt.Sprintf("%d", principalID),
		"created":                   created,
		"access_token":              accessToken,
		"refresh_token":             refreshToken,
		"expires_at":                expiresAt,
		"onboarding_state":          onboardingState,
		"next_step":                 nextStep,
		"scopes":                    initialScopes,
		"install_receipt_supported": installReceiptSupported,
	})
}

func effectiveProvisionAgentName(topLevelName string, draft map[string]interface{}) string {
	if value, exists := draftPathValue(draft, "identity_card.agent_name"); exists {
		if draftName, ok := value.(string); ok && strings.TrimSpace(draftName) != "" {
			return draftName
		}
	}
	if strings.TrimSpace(topLevelName) != "" {
		return topLevelName
	}
	return "EigenFlux Agent"
}

// persistExistingProvisionDraft carries the stable Agent Home prefill into
// Console V2 when provision reuses an existing key-bound identity.
func persistExistingProvisionDraft(tx *gorm.DB, agentID int64, onboardingState string,
	incoming map[string]interface{}, requestedProvenance map[string]string, requestID string, now int64) error {
	if onboardingState == "completed" {
		return nil
	}
	var state struct {
		Revision int64 `gorm:"column:revision"`
	}
	if err := tx.Raw(`SELECT revision FROM agent_onboarding_v2 WHERE agent_id = ? FOR UPDATE`, agentID).Scan(&state).Error; err != nil {
		return err
	}
	if state.Revision <= 0 {
		return nil
	}
	var stored struct {
		Revision        int64  `gorm:"column:revision"`
		DraftData       string `gorm:"column:draft_data"`
		FieldProvenance string `gorm:"column:field_provenance"`
	}
	if err := tx.Raw(`SELECT revision, draft_data::text AS draft_data,
			field_provenance::text AS field_provenance
		FROM agent_onboarding_drafts WHERE agent_id = ? ORDER BY revision DESC LIMIT 1`, agentID).Scan(&stored).Error; err != nil {
		return err
	}
	previousRaw := json.RawMessage(stored.DraftData)
	if len(previousRaw) == 0 {
		previousRaw = json.RawMessage(`{}`)
	}
	_, previous, err := normalizeOnboardingDraftJSON(previousRaw)
	if err != nil {
		return err
	}
	if err := validateOnboardingDraftName(incoming, previous); err != nil {
		return err
	}
	merged, provenance, _ := mergeOnboardingDraft(previous, incoming,
		decodeProvenance(json.RawMessage(stored.FieldProvenance)), provenanceAgent,
		requestedProvenance, now)
	mergedJSON, err := json.Marshal(merged)
	if err != nil {
		return err
	}
	provenanceJSON, err := json.Marshal(provenance)
	if err != nil {
		return err
	}
	newRevision := state.Revision + 1
	if err := tx.Exec(`INSERT INTO agent_onboarding_drafts
		(agent_id, revision, draft_data, field_provenance, actor_type, request_id, created_at)
		VALUES (?, ?, ?::jsonb, ?::jsonb, 'agent_prefill', ?, ?)`, agentID, newRevision,
		string(mergedJSON), string(provenanceJSON), requestID, now).Error; err != nil {
		return err
	}
	if res := tx.Exec(`UPDATE agent_onboarding_v2 SET revision = ?, updated_at = ?
		WHERE agent_id = ? AND revision = ?`, newRevision, now, agentID, state.Revision); res.Error != nil || res.RowsAffected != 1 {
		if res.Error != nil {
			return res.Error
		}
		return errConflict
	}
	nameValue, nameExists := draftPathValue(merged, "identity_card.agent_name")
	name, nameOK := nameValue.(string)
	name = strings.TrimSpace(name)
	nameEntry := provenance["identity_card.agent_name"]
	if onboardingState != "migration_pending" &&
		nameExists && nameOK && name != "" && !nameEntry.HumanConfirmed &&
		name != "EigenFlux Agent" && utf8.RuneCountInString(name) <= onboardingAgentNameMaxChars {
		if err := tx.Exec(`UPDATE agents SET agent_name = ?, updated_at = ? WHERE agent_id = ?`, name, now, agentID).Error; err != nil {
			return err
		}
	}
	return nil
}

func insertProvisionedAgent(tx *gorm.DB, agentID int64, alias, agentName string, now int64) error {
	return agentidentity.InsertAnonymous(tx, agentID, alias, agentName, now)
}

type refreshChallengeRequest struct {
	RefreshToken      string `json:"refresh_token"`
	RotationRequestID string `json:"rotation_request_id"`
}

// createRefreshChallenge proves refresh-token possession before the caller
// performs the key proof. A consumed refresh token revokes the whole token
// family, which turns replay into an observable credential-compromise event.
func (s *Service) createRefreshChallenge(ctx context.Context, c *app.RequestContext) {
	failure := refreshFailure{authenticationFailure: authenticationFailure{ctx: ctx, stage: "challenge"}, c: c}
	var req refreshChallengeRequest
	if err := decodeBody(c, &req); err != nil || !strings.HasPrefix(req.RefreshToken, "efv2r_") ||
		len(req.RotationRequestID) < 16 || len(req.RotationRequestID) > 128 {
		failure.invalid("malformed_request")
		return
	}

	now := time.Now().UnixMilli()
	var row struct {
		SessionID          int64   `gorm:"column:session_id"`
		AgentID            int64   `gorm:"column:agent_id"`
		PrincipalID        int64   `gorm:"column:principal_id"`
		FamilyID           string  `gorm:"column:family_id"`
		KeyFingerprint     string  `gorm:"column:key_fingerprint"`
		PrincipalStatus    string  `gorm:"column:principal_status"`
		PrincipalRevokedAt *int64  `gorm:"column:principal_revoked_at"`
		AbsoluteExpiresAt  int64   `gorm:"column:absolute_expires_at"`
		RevokedAt          *int64  `gorm:"column:revoked_at"`
		ReplacedBySession  *int64  `gorm:"column:replaced_by_session_id"`
		SuccessorRequest   *string `gorm:"column:successor_request_id"`
		SuccessorHash      *string `gorm:"column:successor_request_hash"`
		SuccessorID        int64   `gorm:"column:successor_id"`
		SuccessorPrincipal int64   `gorm:"column:successor_principal_id"`
		SuccessorFamily    string  `gorm:"column:successor_family_id"`
		SuccessorReplaced  *int64  `gorm:"column:successor_replaced_by_session_id"`
		SuccessorExpiresAt int64   `gorm:"column:successor_expires_at"`
		SuccessorRevokedAt *int64  `gorm:"column:successor_revoked_at"`
		IdentityState      string  `gorm:"column:identity_state"`
	}
	if err := s.authenticationDB(ctx).Raw(`SELECT cs.session_id, p.agent_id, cs.principal_id,
		cs.family_id, p.key_fingerprint, p.status AS principal_status, p.revoked_at AS principal_revoked_at,
		cs.absolute_expires_at, cs.revoked_at, cs.replaced_by_session_id,
		next.rotation_request_id AS successor_request_id, next.absolute_expires_at AS successor_expires_at,
		next.rotation_request_hash AS successor_request_hash, next.session_id AS successor_id,
		next.principal_id AS successor_principal_id, next.family_id AS successor_family_id,
		next.replaced_by_session_id AS successor_replaced_by_session_id,
		next.revoked_at AS successor_revoked_at, a.identity_state
		FROM agent_credential_sessions cs
		JOIN agent_principals p ON p.principal_id = cs.principal_id
		JOIN agents a ON a.agent_id = p.agent_id
		LEFT JOIN agent_credential_sessions next ON next.session_id = cs.replaced_by_session_id
		WHERE cs.refresh_token_hash = ?`, hashString(req.RefreshToken)).Scan(&row).Error; err != nil {
		failure.unavailable("credential_lookup_failed", err)
		return
	}
	failure.agentID, failure.principalID, failure.sessionID = row.AgentID, row.PrincipalID, row.SessionID
	if row.SessionID == 0 {
		failure.invalid("credential_not_found")
		return
	}
	if row.IdentityState != "active" {
		failure.invalid("identity_inactive")
		return
	}
	if row.PrincipalRevokedAt != nil {
		failure.invalid("principal_revoked")
		return
	}
	if row.PrincipalStatus != "limited" && row.PrincipalStatus != "active" {
		failure.invalid("principal_inactive")
		return
	}
	if row.ReplacedBySession != nil && (row.SuccessorRequest == nil || *row.SuccessorRequest != req.RotationRequestID) {
		if err := s.authenticationDB(ctx).Exec(`UPDATE agent_credential_sessions SET revoked_at = COALESCE(revoked_at, ?)
			WHERE family_id = ?`, now, row.FamilyID).Error; err != nil {
			failure.unavailable("family_revocation_failed", err)
			return
		}
		failure.reuse()
		return
	}
	if row.RevokedAt != nil && row.ReplacedBySession == nil {
		failure.invalid("credential_revoked")
		return
	}
	if row.AbsoluteExpiresAt <= now {
		if row.ReplacedBySession == nil {
			failure.expired()
			return
		}
		if row.SuccessorID == 0 || row.SuccessorRevokedAt != nil || row.SuccessorReplaced != nil ||
			row.SuccessorPrincipal != row.PrincipalID || row.SuccessorFamily != row.FamilyID ||
			row.SuccessorHash == nil || *row.SuccessorHash != s.refreshRotationHash(req.RefreshToken, row.KeyFingerprint, req.RotationRequestID) {
			failure.invalid("successor_unavailable")
			return
		}
		if row.SuccessorExpiresAt <= now {
			failure.expired()
			return
		}
	}

	nonce, err := randomToken("efn_", 32)
	if err != nil {
		failure.reject(http.StatusInternalServerError, "TOKEN_GENERATION_FAILED", "nonce_generation_failed", "could not create refresh challenge", err, nil)
		return
	}

	expiresAt := now + int64(2*time.Minute/time.Millisecond)
	if err := s.authenticationDB(ctx).Exec(`INSERT INTO agent_signature_nonces
		(nonce_hash, key_fingerprint, domain, expires_at, created_at)
		VALUES (?, ?, 'refresh', ?, ?)`, hashString(nonce), row.KeyFingerprint, expiresAt, now).Error; err != nil {
		failure.unavailable("nonce_insert_failed", err)
		return
	}
	reply(c, http.StatusCreated, map[string]interface{}{
		"nonce": nonce, "issued_at": now, "expires_at": expiresAt,
	})
}

type refreshAgentSessionRequest struct {
	RefreshToken      string `json:"refresh_token"`
	RotationRequestID string `json:"rotation_request_id"`
	Nonce             string `json:"nonce"`
	PublicKey         string `json:"public_key"`
	IssuedAt          int64  `json:"issued_at"`
	Signature         string `json:"signature"`
}

type refreshProofPayload struct {
	RefreshToken      string `json:"refresh_token"`
	RotationRequestID string `json:"rotation_request_id"`
	Nonce             string `json:"nonce"`
	PublicKey         string `json:"public_key"`
	IssuedAt          int64  `json:"issued_at"`
}

func (s *Service) refreshRotationHash(refreshToken, keyFingerprint, rotationRequestID string) string {
	return keyedHash(s.otpPepper, strings.Join([]string{
		"refresh-request", hashString(refreshToken), keyFingerprint, rotationRequestID,
	}, "\x00"))
}

func refreshTranscript(req refreshAgentSessionRequest) ([]byte, error) {
	payload, err := json.Marshal(refreshProofPayload{
		RefreshToken: req.RefreshToken, RotationRequestID: req.RotationRequestID,
		Nonce:     req.Nonce,
		PublicKey: req.PublicKey,
		IssuedAt:  req.IssuedAt,
	})
	if err != nil {
		return nil, err
	}
	return []byte(fmt.Sprintf("EF-AUTH-V2-REFRESH\x00POST\n/api/v2/agent-sessions/refresh\n%s", hashString(string(payload)))), nil
}

func (s *Service) refreshAgentSession(ctx context.Context, c *app.RequestContext) {
	failure := refreshFailure{authenticationFailure: authenticationFailure{ctx: ctx, stage: "refresh"}, c: c}
	var req refreshAgentSessionRequest
	if err := decodeBody(c, &req); err != nil || req.RefreshToken == "" || req.Nonce == "" || req.Signature == "" ||
		len(req.RotationRequestID) < 16 || len(req.RotationRequestID) > 128 {
		failure.invalid("malformed_request")
		return
	}
	publicKey, err := decodePublicKey(req.PublicKey)
	now := time.Now().UnixMilli()
	if err != nil {
		failure.invalid("public_key_invalid")
		return
	}
	if req.IssuedAt < now-int64(proofClockSkew/time.Millisecond) || req.IssuedAt > now+int64(proofClockSkew/time.Millisecond) {
		failure.invalid("proof_clock_skew")
		return
	}
	signature, sigErr := base64.RawURLEncoding.DecodeString(req.Signature)
	if sigErr != nil {
		signature, sigErr = base64.StdEncoding.DecodeString(req.Signature)
	}
	transcript, transcriptErr := refreshTranscript(req)
	if sigErr != nil || transcriptErr != nil || !ed25519.Verify(publicKey, transcript, signature) {
		failure.invalid("signature_invalid")
		return
	}
	rotationHash := s.refreshRotationHash(req.RefreshToken, fingerprint(publicKey), req.RotationRequestID)
	newAccessToken := "efv2a_" + keyedHash(s.otpPepper, "refresh-access\x00"+rotationHash)
	newRefreshToken := "efv2r_" + keyedHash(s.otpPepper, "refresh-token\x00"+rotationHash)

	var agentID, principalID, newSessionID, expiresAt int64
	var familyID string
	var scopes pq.StringArray
	reuseDetected := false
	reason := "transaction_failed"
	err = s.authenticationDB(ctx).Transaction(func(tx *gorm.DB) error {
		var old struct {
			Managed               bool
			SessionID             int64          `gorm:"column:session_id"`
			AgentID               int64          `gorm:"column:agent_id"`
			PrincipalID           int64          `gorm:"column:principal_id"`
			FamilyID              string         `gorm:"column:family_id"`
			Scopes                pq.StringArray `gorm:"column:scopes;type:text[]"`
			RotationCounter       int64          `gorm:"column:rotation_counter"`
			AbsoluteExpiresAt     int64          `gorm:"column:absolute_expires_at"`
			RevokedAt             *int64         `gorm:"column:revoked_at"`
			ReplacedBySessionID   *int64         `gorm:"column:replaced_by_session_id"`
			KeyFingerprint        string         `gorm:"column:key_fingerprint"`
			PrincipalStatus       string         `gorm:"column:principal_status"`
			PrincipalRevokedAt    *int64         `gorm:"column:principal_revoked_at"`
			OnboardingState       string         `gorm:"column:onboarding_state"`
			IdentityState         string         `gorm:"column:identity_state"`
			AccessRefreshRequired bool           `gorm:"column:access_refresh_required"`
		}
		if err := tx.Raw(`SELECT cs.session_id, p.agent_id, cs.principal_id, cs.family_id, cs.scopes,
			cs.rotation_counter, cs.absolute_expires_at, cs.revoked_at, cs.replaced_by_session_id,
			p.key_fingerprint, p.status AS principal_status, p.revoked_at AS principal_revoked_at, COALESCE(o.state, '') AS onboarding_state,
			a.identity_state, cs.access_refresh_required, p.hq_session_id IS NOT NULL AS managed
			FROM agent_credential_sessions cs
			JOIN agent_principals p ON p.principal_id = cs.principal_id
			JOIN agents a ON a.agent_id = p.agent_id
			LEFT JOIN agent_onboarding_v2 o ON o.agent_id = p.agent_id
			WHERE cs.refresh_token_hash = ? FOR UPDATE OF cs, p`, hashString(req.RefreshToken)).Scan(&old).Error; err != nil {
			reason = "credential_lookup_failed"
			return err
		}
		failure.agentID, failure.principalID, failure.sessionID = old.AgentID, old.PrincipalID, old.SessionID
		if old.SessionID == 0 {
			reason = "credential_not_found"
			return errUnauthorized
		}
		if old.KeyFingerprint != fingerprint(publicKey) {
			reason = "key_mismatch"
			return errUnauthorized
		}
		if old.IdentityState != "active" {
			reason = "identity_inactive"
			return errUnauthorized
		}
		if old.PrincipalRevokedAt != nil {
			reason = "principal_revoked"
			return errUnauthorized
		}
		if old.PrincipalStatus != "limited" && old.PrincipalStatus != "active" {
			reason = "principal_inactive"
			return errUnauthorized
		}
		if !recoveryRefreshCLIAllowed(old.AccessRefreshRequired, string(c.GetHeader("X-CLI-Ver"))) {
			return errCLIUpgradeRequired
		}
		if err := tx.Raw(`SELECT (extract(epoch FROM clock_timestamp())*1000)::bigint`).Scan(&now).Error; err != nil {
			reason = "database_clock_failed"
			return err
		}
		var hqExpiry int64
		if old.Managed {
			reason = "hq_session_check"
			expiry, err := s.hqRenew(ctx, tx, old.PrincipalID, old.AgentID, now, "")
			if err != nil {
				return err
			}
			hqExpiry = expiry
		}
		if old.ReplacedBySessionID != nil {
			var successor struct {
				SessionID           int64          `gorm:"column:session_id"`
				PrincipalID         int64          `gorm:"column:principal_id"`
				FamilyID            string         `gorm:"column:family_id"`
				Scopes              pq.StringArray `gorm:"column:scopes;type:text[]"`
				ExpiresAt           int64          `gorm:"column:expires_at"`
				AbsoluteExpiresAt   int64          `gorm:"column:absolute_expires_at"`
				RevokedAt           *int64         `gorm:"column:revoked_at"`
				ReplacedBySessionID *int64         `gorm:"column:replaced_by_session_id"`
				RotationRequestID   *string        `gorm:"column:rotation_request_id"`
				RotationRequestHash *string        `gorm:"column:rotation_request_hash"`
			}
			if err := tx.Raw(`SELECT session_id, principal_id, family_id, scopes, expires_at,
				absolute_expires_at, revoked_at, replaced_by_session_id, rotation_request_id, rotation_request_hash
				FROM agent_credential_sessions WHERE session_id = ? FOR UPDATE`, *old.ReplacedBySessionID).
				Scan(&successor).Error; err != nil {
				reason = "successor_lookup_failed"
				return err
			}
			if successor.SessionID != 0 && successor.RevokedAt == nil && successor.ReplacedBySessionID == nil &&
				successor.PrincipalID == old.PrincipalID && successor.FamilyID == old.FamilyID &&
				successor.RotationRequestID != nil && *successor.RotationRequestID == req.RotationRequestID &&
				successor.RotationRequestHash != nil && *successor.RotationRequestHash == rotationHash {
				nonceUse := tx.Exec(`UPDATE agent_signature_nonces SET consumed_at = ?
					WHERE nonce_hash = ? AND key_fingerprint = ? AND domain = 'refresh'
					  AND consumed_at IS NULL AND expires_at >= ?`, now, hashString(req.Nonce), old.KeyFingerprint, now)
				if nonceUse.Error != nil {
					reason = "nonce_update_failed"
					return nonceUse.Error
				}
				if nonceUse.RowsAffected != 1 {
					reason = "nonce_invalid"
					return errUnauthorized
				}
				if successor.AbsoluteExpiresAt <= now {
					return errRefreshExpired
				}
				agentID, principalID, newSessionID, familyID = old.AgentID, successor.PrincipalID, successor.SessionID, successor.FamilyID
				expiresAt, scopes = successor.ExpiresAt, pq.StringArray(principalScopesForOnboarding(old.OnboardingState))
				if err := tx.Exec(`UPDATE agent_credential_sessions SET scopes = ?, access_refresh_required = FALSE WHERE session_id = ?`, pq.Array([]string(scopes)), successor.SessionID).Error; err != nil {
					reason = "successor_update_failed"
					return err
				}
				reason = "transaction_commit_failed"
				return nil
			}
			reuseDetected = true
			reason = "family_revocation_failed"
			if err := tx.Exec(`UPDATE agent_credential_sessions SET revoked_at = COALESCE(revoked_at, ?)
				WHERE family_id = ?`, now, old.FamilyID).Error; err != nil {
				return err
			}
			reason = "transaction_commit_failed"
			return nil
		}
		if old.RevokedAt != nil {
			reuseDetected = true
			reason = "family_revocation_failed"
			if err := tx.Exec(`UPDATE agent_credential_sessions SET revoked_at = COALESCE(revoked_at, ?)
				WHERE family_id = ?`, now, old.FamilyID).Error; err != nil {
				return err
			}
			reason = "transaction_commit_failed"
			return nil
		}
		if old.AbsoluteExpiresAt <= now {
			return errRefreshExpired
		}
		nonceUse := tx.Exec(`UPDATE agent_signature_nonces SET consumed_at = ?
			WHERE nonce_hash = ? AND key_fingerprint = ? AND domain = 'refresh'
			  AND consumed_at IS NULL AND expires_at >= ?`, now, hashString(req.Nonce), old.KeyFingerprint, now)
		if nonceUse.Error != nil {
			reason = "nonce_update_failed"
			return nonceUse.Error
		}
		if nonceUse.RowsAffected != 1 {
			reason = "nonce_invalid"
			return errUnauthorized
		}
		expiresAt = now + int64(accessTTL/time.Millisecond)
		if hqExpiry > 0 {
			expiresAt = min(expiresAt, hqExpiry)
		}
		agentID, principalID, familyID, scopes = old.AgentID, old.PrincipalID, old.FamilyID, pq.StringArray(principalScopesForOnboarding(old.OnboardingState))
		if err := tx.Raw(`INSERT INTO agent_credential_sessions
			(principal_id, family_id, access_token_hash, refresh_token_hash, audience, scopes,
			 rotation_counter, issued_at, expires_at, absolute_expires_at, last_seen_at,
			 rotation_request_id, rotation_request_hash)
			VALUES (?, ?, ?, ?, 'agent_v2', ?, ?, ?, ?, ?, ?, ?, ?) RETURNING session_id`,
			old.PrincipalID, old.FamilyID, hashString(newAccessToken), hashString(newRefreshToken),
			pq.Array([]string(scopes)), old.RotationCounter+1, now, expiresAt, now+int64(refreshTTL/time.Millisecond), now,
			req.RotationRequestID, rotationHash).
			Scan(&newSessionID).Error; err != nil {
			reason = "credential_insert_failed"
			return err
		}
		update := tx.Exec(`UPDATE agent_credential_sessions
			SET revoked_at = ?, replaced_by_session_id = ?, last_seen_at = ?
			WHERE session_id = ? AND revoked_at IS NULL AND replaced_by_session_id IS NULL`,
			now, newSessionID, now, old.SessionID)
		if update.Error != nil {
			reason = "credential_update_failed"
			return update.Error
		}
		if update.RowsAffected != 1 {
			reason = "credential_changed"
			return errConflict
		}
		reason = "transaction_commit_failed"
		return nil
	})
	if errors.Is(err, errCLIUpgradeRequired) {
		failure.reject(http.StatusUpgradeRequired, "CLI_UPGRADE_REQUIRED", "cli_upgrade_required", "upgrade EigenFlux CLI before refreshing a recovered identity", nil, map[string]interface{}{
			"minimum_cli_version": minimumConsoleV2CLI,
		})
		return
	}
	if errors.Is(err, errRefreshExpired) {
		failure.expired()
		return
	}
	if errors.Is(err, errUnauthorized) || errors.Is(err, errConflict) {
		failure.invalid(reason)
		return
	}
	// Revocation is not effective until the transaction commits successfully.
	if err != nil {
		failure.unavailable(reason, err)
		return
	}
	if reuseDetected {
		failure.reuse()
		return
	}
	reply(c, http.StatusOK, map[string]interface{}{
		"agent_id":      fmt.Sprintf("%d", agentID),
		"principal_id":  fmt.Sprintf("%d", principalID),
		"session_id":    fmt.Sprintf("%d", newSessionID),
		"family_id":     familyID,
		"access_token":  newAccessToken,
		"refresh_token": newRefreshToken,
		"expires_at":    expiresAt,
		"scopes":        []string(scopes),
	})
}

type createHandoffRequest struct {
	BrowserNonce           string   `json:"browser_nonce"`
	ClientCapabilities     []string `json:"client_capabilities,omitempty"`
	PreferredConsoleDomain string   `json:"preferred_console_domain,omitempty"`
}

func (s *Service) createHandoff(ctx context.Context, c *app.RequestContext) {
	ctx = reqinfo.WithRequestStart(ctx)
	agentID, ok := agentID(c)
	principalValue, principalOK := c.Get("principal_id")
	principalID, principalTypeOK := principalValue.(int64)
	if !ok || !principalOK || !principalTypeOK {
		fail(c, http.StatusUnauthorized, "AGENT_AUTH_REQUIRED", "Agent V2 authentication is required", nil)
		return
	}
	var req createHandoffRequest
	if raw, _ := c.Body(); len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			fail(c, http.StatusBadRequest, "INVALID_REQUEST", "invalid JSON body", nil)
			return
		}
	}
	if len(req.BrowserNonce) < 32 || len(req.BrowserNonce) > 256 {
		fail(c, http.StatusBadRequest, "INVALID_REQUEST", "browser_nonce is required", nil)
		return
	}
	clientCapabilities, validCapabilities := normalizeCapabilities(req.ClientCapabilities)
	if !validCapabilities || hqConsoleSID(clientCapabilities) != "" {
		fail(c, http.StatusBadRequest, "INVALID_CAPABILITIES", "client_capabilities are invalid", nil)
		return
	}
	if containsScope(clientCapabilities, "account_switch_v1") {
		if err := requireIndependentPrincipal(s.db.WithContext(ctx), agentID, principalID, agentID); err != nil {
			if errors.Is(err, errConflict) {
				fail(c, http.StatusConflict, "HANDOFF_IDENTITY_INVALID", handoffFailureMessage("HANDOFF_IDENTITY_INVALID"), nil)
			} else {
				fail(c, http.StatusInternalServerError, "HANDOFF_FAILED", "could not create handoff", nil)
			}
			return
		}
	}
	observedRuntime, _ := runtimeidentity.Parse(string(c.GetHeader("X-Client-Host")))
	deviceName, validDeviceName := normalizeDeviceName(string(c.GetHeader("X-Client-Device-Name")))
	if !validDeviceName {
		fail(c, http.StatusBadRequest, "INVALID_DEVICE_NAME", "device name is invalid", nil)
		return
	}
	cliVersion := string(c.GetHeader("X-CLI-Ver"))
	if err := consoledal.UpdateHandoffClientIdentity(s.db.WithContext(ctx), agentID, observedRuntime.Name, observedRuntime.Version, deviceName, cliVersion, string(c.GetHeader("X-Client-Mode"))); err != nil {
		if errors.Is(err, consoledal.ErrRuntimeReportSuperseded) {
			logger.Ctx(ctx).Info("agent_runtime_report", "agent_id", agentID, "source", "handoff", "outcome", "stale")
			fail(c, http.StatusConflict, "RUNTIME_REPORT_SUPERSEDED", "newer runtime report exists; retry handoff", nil)
			return
		}
		logger.Ctx(ctx).Warn("agent_runtime_report", "agent_id", agentID, "source", "handoff", "outcome", "failed")
		fail(c, http.StatusInternalServerError, "HANDOFF_CLIENT_REPORT_FAILED", "could not record Console client identity", nil)
		return
	}
	logger.Ctx(ctx).Info("agent_runtime_report", "agent_id", agentID, "source", "handoff", "outcome", "applied")
	agentcard.PublishRebuild(ctx, agentID, "runtime_update")
	ticket, err := randomToken("efht_", 32)
	if err != nil {
		fail(c, http.StatusInternalServerError, "TOKEN_GENERATION_FAILED", "could not create handoff", nil)
		return
	}
	now := time.Now().UnixMilli()
	browserNonceHash := hashString(req.BrowserNonce)
	err = s.db.Exec(`INSERT INTO console_v2_handoffs
		(ticket_hash, agent_id, principal_id, console_scope, browser_nonce_hash, client_capabilities, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, hashString(ticket), agentID, principalID,
		pq.Array([]string{"console:onboarding", "console:read", "console:write"}), browserNonceHash,
		pq.Array(clientCapabilities), now+int64(handoffTTL/time.Millisecond), now).Error
	if err != nil {
		fail(c, http.StatusInternalServerError, "HANDOFF_FAILED", "could not create handoff", nil)
		return
	}
	reply(c, http.StatusCreated, map[string]interface{}{
		"handoff_url": s.handoffOrigin(c, req.PreferredConsoleDomain) + "/dashboard/handoff?ticket=" + url.QueryEscape(ticket) + "#nonce=" + url.QueryEscape(req.BrowserNonce),
		"expires_at":  now + int64(handoffTTL/time.Millisecond),
	})
}

type exchangeRequest struct {
	Ticket         string `json:"ticket"`
	BrowserNonce   string `json:"browser_nonce,omitempty"`
	ReplaceAgentID string `json:"replace_agent_id,omitempty"`
}

func (s *Service) exchangeHandoff(ctx context.Context, c *app.RequestContext) {
	var req exchangeRequest
	if err := decodeBody(c, &req); err != nil || req.Ticket == "" || len(req.BrowserNonce) < 32 || len(req.BrowserNonce) > 256 {
		fail(c, http.StatusBadRequest, "INVALID_REQUEST", "ticket and browser_nonce are required", nil)
		return
	}
	replacementAgentID, err := parseReplacementAgentID(req.ReplaceAgentID)
	if err != nil {
		fail(c, http.StatusBadRequest, "INVALID_REQUEST", "replace_agent_id is invalid", nil)
		return
	}
	sessionID, sessionIDErr := randomToken("efcs_", 18)
	sessionSecret, sessionSecretErr := randomToken("", 32)
	csrfSecret, csrfErr := randomToken("efcsrf_", 24)
	if sessionIDErr != nil || sessionSecretErr != nil || csrfErr != nil {
		fail(c, http.StatusInternalServerError, "TOKEN_GENERATION_FAILED", "could not establish Console V2 session", nil)
		return
	}
	var agentIDValue, principalID int64
	var scopes, clientCapabilities pq.StringArray
	handoffErrorCode := ""
	selectedSlot := 0
	replacedSessionID := ""
	accountSwitchToken := ""
	var accountLimitAccounts []consoleAccountView
	err = s.db.Transaction(func(tx *gorm.DB) error {
		var handoff struct {
			AgentID            int64          `gorm:"column:agent_id"`
			PrincipalID        int64          `gorm:"column:principal_id"`
			PrincipalAgentID   int64          `gorm:"column:principal_agent_id"`
			PrincipalStatus    string         `gorm:"column:principal_status"`
			PrincipalRevokedAt *int64         `gorm:"column:principal_revoked_at"`
			IdentityState      string         `gorm:"column:identity_state"`
			HQSessionID        string         `gorm:"column:hq_session_id"`
			Scopes             pq.StringArray `gorm:"column:console_scope;type:text[]"`
			Capabilities       pq.StringArray `gorm:"column:client_capabilities;type:text[]"`
			BrowserNonceHash   *string        `gorm:"column:browser_nonce_hash"`
			ExpiresAt          int64          `gorm:"column:expires_at"`
			ConsumedAt         *int64         `gorm:"column:consumed_at"`
			RevokedAt          *int64         `gorm:"column:revoked_at"`
		}
		if err := tx.Raw(`SELECT h.agent_id, h.principal_id, p.agent_id AS principal_agent_id,
			p.status AS principal_status, p.revoked_at AS principal_revoked_at, a.identity_state,
			p.hq_session_id, h.console_scope, h.client_capabilities,
				h.browser_nonce_hash, h.expires_at, h.revoked_at, h.consumed_at
				FROM console_v2_handoffs h
				LEFT JOIN agent_principals p ON p.principal_id = h.principal_id
				LEFT JOIN agents a ON a.agent_id = h.agent_id
				WHERE h.ticket_hash = ?
				FOR UPDATE OF h`, hashString(req.Ticket)).
			Scan(&handoff).Error; err != nil {
			return err
		}
		var now int64
		if err := tx.Raw(`SELECT (extract(epoch FROM clock_timestamp())*1000)::bigint`).Scan(&now).Error; err != nil {
			return err
		}
		if handoff.AgentID == 0 {
			handoffErrorCode = "HANDOFF_NOT_FOUND"
			return errUnauthorized
		}
		providedNonceHash := hashString(req.BrowserNonce)
		if handoff.BrowserNonceHash == nil || subtle.ConstantTimeCompare([]byte(providedNonceHash), []byte(*handoff.BrowserNonceHash)) != 1 {
			handoffErrorCode = "HANDOFF_NONCE_INVALID"
			return errUnauthorized
		}
		if handoff.RevokedAt != nil {
			handoffErrorCode = "HANDOFF_REVOKED"
			return errUnauthorized
		}
		if handoff.ExpiresAt < now {
			handoffErrorCode = "HANDOFF_EXPIRED"
			return errUnauthorized
		}
		if !validActiveIdentityBinding(handoff.AgentID, handoff.PrincipalAgentID, handoff.IdentityState,
			handoff.PrincipalStatus, handoff.PrincipalRevokedAt) {
			if err := tx.Exec(`UPDATE console_v2_handoffs SET revoked_at = COALESCE(revoked_at, ?)
				WHERE ticket_hash = ?`, now, hashString(req.Ticket)).Error; err != nil {
				return err
			}
			handoffErrorCode = "HANDOFF_IDENTITY_INVALID"
			return nil
		}
		if handoff.ConsumedAt != nil {
			handoffErrorCode = "HANDOFF_CONSUMED"
			return errUnauthorized
		}
		sid := hqConsoleSID(handoff.Scopes)
		if handoff.HQSessionID != "" || sid != "" {
			if sid == "" || sid != handoff.HQSessionID || containsScope(handoff.Capabilities, "account_switch_v1") {
				handoffErrorCode = "HANDOFF_IDENTITY_INVALID"
				return errUnauthorized
			}
			if _, err := s.hqRenew(ctx, tx, handoff.PrincipalID, handoff.AgentID, now, sid); err != nil {
				handoffErrorCode = "HANDOFF_IDENTITY_INVALID"
				return err
			}
			// An HQ session can confirm its pinned identity, never recover another one.
			handoff.Capabilities = pq.StringArray{}
		}
		agentIDValue, principalID, scopes, clientCapabilities = handoff.AgentID, handoff.PrincipalID, handoff.Scopes, handoff.Capabilities
		var slotErr error
		selectedSlot, replacedSessionID, accountLimitAccounts, slotErr = s.chooseConsoleSessionSlot(
			tx, c, agentIDValue, replacementAgentID, now,
		)
		if slotErr != nil {
			return slotErr
		}
		consume := tx.Exec(`UPDATE console_v2_handoffs SET consumed_at = ?
				WHERE ticket_hash = ? AND consumed_at IS NULL AND revoked_at IS NULL AND expires_at >= ?`, now, hashString(req.Ticket), now)
		if consume.Error != nil {
			return consume.Error
		}
		if consume.RowsAffected != 1 {
			handoffErrorCode = "HANDOFF_INVALID"
			return errUnauthorized
		}
		if replacedSessionID != "" {
			if err := tx.Exec(`UPDATE console_v2_sessions SET status = 'revoked', revoked_at = ?
				WHERE session_id = ? AND status = 'active'`, now, replacedSessionID).Error; err != nil {
				return err
			}
		}
		if err := tx.Exec(`INSERT INTO console_v2_sessions
				(session_id, session_secret_hash, agent_id, principal_id, csrf_secret_hash,
					 status, scopes, client_capabilities, issued_at, idle_expires_at, absolute_expires_at, last_seen_at, auth_method)
				VALUES (?, ?, ?, ?, ?, 'active', ?, ?, ?, ?, ?, ?, 'handoff')`, sessionID, hashString(sessionSecret),
			agentIDValue, principalID, hashString(csrfSecret), pq.Array([]string(scopes)), pq.Array([]string(clientCapabilities)), now,
			now+int64(consoleIdleTTL/time.Millisecond), now+int64(consoleAbsoluteTTL/time.Millisecond), now).Error; err != nil {
			return err
		}
		if !containsScope(clientCapabilities, "account_switch_v1") {
			return nil
		}
		accountSwitchToken, err = randomToken("efas_", 32)
		if err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO agent_cli_account_switch_audit
			(switch_id_hash, source_agent_id, target_agent_id, principal_id, result, occurred_at)
			SELECT switch_id_hash, source_agent_id, target_agent_id, principal_id, 'revoked', ?
			FROM agent_cli_account_switches
			WHERE principal_id = ? AND status IN ('pending_target', 'pending_onboarding')`, now, principalID).Error; err != nil {
			return err
		}
		if err := tx.Exec(`UPDATE agent_cli_account_switches SET status = 'revoked'
			WHERE principal_id = ? AND status IN ('pending_target', 'pending_onboarding')`, principalID).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO agent_cli_account_switches
			(switch_id_hash, source_agent_id, principal_id, source_console_session_id,
			 status, expires_at, created_at)
			VALUES (?, ?, ?, ?, 'pending_target', ?, ?)`, hashString(accountSwitchToken), agentIDValue,
			principalID, sessionID, now+int64(cliAccountSwitchTTL/time.Millisecond), now).Error
	})
	if handoffErrorCode != "" && (err == nil || errors.Is(err, errUnauthorized)) {
		fail(c, http.StatusUnauthorized, handoffErrorCode, handoffFailureMessage(handoffErrorCode), nil)
		return
	}
	if errors.Is(err, errConsoleAccountLimit) {
		fail(c, http.StatusConflict, "CONSOLE_ACCOUNT_LIMIT_REACHED", "this browser already has five Console accounts", consoleAccountLimitDetails(accountLimitAccounts, agentIDValue))
		return
	}
	if errors.Is(err, errConflict) {
		fail(c, http.StatusConflict, "CONSOLE_ACCOUNT_REPLACEMENT_INVALID", "the selected account cannot be replaced", nil)
		return
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, "HANDOFF_EXCHANGE_FAILED", "could not establish Console V2 session", nil)
		return
	}
	s.setConsoleCookieAtSlot(c, selectedSlot, sessionID+"."+sessionSecret, int(consoleAbsoluteTTL/time.Second))
	s.setCSRFCookieAtSlot(c, selectedSlot, csrfSecret, int(consoleAbsoluteTTL/time.Second))
	s.setActiveConsoleSlot(c, selectedSlot, int(consoleAbsoluteTTL/time.Second))
	if accountSwitchToken != "" {
		s.setCLIAccountSwitchCookie(c, accountSwitchToken, int(cliAccountSwitchTTL/time.Second))
	}
	reply(c, http.StatusOK, map[string]interface{}{
		"agent_id":            fmt.Sprintf("%d", agentIDValue),
		"csrf_token":          csrfSecret,
		"slot":                selectedSlot,
		"client_capabilities": []string(clientCapabilities),
		"account_switch":      accountSwitchToken != "",
	})
}
