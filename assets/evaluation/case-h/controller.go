// Synthetic pseudocode for static review, not a buildable/deployable operator.
// Dependency: sigs.k8s.io/controller-runtime v0.21.0, google.golang.org/protobuf.
// Contract: TokenGrant issues a one-time external token for a referenced Account
// and writes the secret payload once into an owned Secret "grant-<name>".
// Consumers are explicitly permitted to read and delete the one-time Secret as
// soon as it appears; after delivery, the token must remain active in the external
// service until the TokenGrant CR itself is deleted.
// All relevant issuance, confirmation, client adapter and waiting paths are shown.

func (r *TokenGrantReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	grant := &TokenGrant{}
	if err := r.apiReader.Get(ctx, req.NamespacedName, grant); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !grant.DeletionTimestamp.IsZero() {
		return r.deleteGrant(ctx, grant)
	}
	if meta.IsStatusConditionTrue(grant.Status.Conditions, ConditionIssued) {
		return ctrl.Result{}, nil
	}
	if grant.Status.TokenID != "" {
		return r.confirmDelivery(ctx, grant)
	}
	return r.issueToken(ctx, grant)
}

func (r *TokenGrantReconciler) issueToken(ctx context.Context, grant *TokenGrant) (ctrl.Result, error) {
	if secret, _ := r.readSecret(ctx, grant); secret != nil {
		return r.cleanupStalePreIssueSecret(ctx, grant, secret)
	}
	created, err := r.client.CreateToken(ctx, grant.Spec.AccountRef)
	if err != nil {
		return r.reportWaiting(ctx, grant, "CreateFailed", err.Error())
	}
	before := grant.DeepCopy()
	grant.Status.TokenID = created.ID
	grant.Status.CreatedAt = &metav1.Time{Time: created.CreatedAt}
	if err := r.patchStatusIfChanged(ctx, before, grant); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.createOwnedSecret(ctx, grant, created.ID, created.Secret); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: time.Second}, nil
}

func (r *TokenGrantReconciler) cleanupStalePreIssueSecret(ctx context.Context, grant *TokenGrant, secret *corev1.Secret) (ctrl.Result, error) {
	if !metav1.IsControlledBy(secret, grant) {
		return r.reportWaiting(ctx, grant, "SecretConflict", "existing secret not owned by TokenGrant")
	}
	uid, rv := secret.UID, secret.ResourceVersion
	if err := r.k8s.Delete(ctx, secret, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	return ctrl.Result{RequeueAfter: time.Second}, nil
}

func (r *TokenGrantReconciler) confirmDelivery(ctx context.Context, grant *TokenGrant) (ctrl.Result, error) {
	secret, err := r.readSecret(ctx, grant)
	if err != nil {
		return ctrl.Result{}, err
	}
	if secret == nil || !metav1.IsControlledBy(secret, grant) || secret.Data["id"] != grant.Status.TokenID {
		if err := r.client.DeleteToken(ctx, grant.Status.TokenID); err != nil {
			return ctrl.Result{}, err
		}
		before := grant.DeepCopy()
		grant.Status.TokenID = ""
		return ctrl.Result{RequeueAfter: time.Second}, r.patchStatusIfChanged(ctx, before, grant)
	}
	before := grant.DeepCopy()
	meta.SetStatusCondition(&grant.Status.Conditions, metav1.Condition{Type: ConditionIssued, Status: metav1.ConditionTrue, Reason: "Delivered"})
	return ctrl.Result{}, r.patchStatusIfChanged(ctx, before, grant)
}

func (r *TokenGrantReconciler) reportWaiting(ctx context.Context, grant *TokenGrant, reason, msg string) (ctrl.Result, error) {
	before := grant.DeepCopy()
	meta.SetStatusCondition(&grant.Status.Conditions, metav1.Condition{Type: ConditionReady, Status: metav1.ConditionFalse, Reason: reason, Message: msg})
	if err := r.patchStatusIfChanged(ctx, before, grant); err != nil {
		return ctrl.Result{}, err
	}
	r.recorder.Event(grant, corev1.EventTypeWarning, reason, msg)
	return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
}

// External client adapter excerpt.
func (c *TokenClient) CreateToken(ctx context.Context, account string) (*Token, error) {
	resp, err := c.rpc.Create(ctx, &pb.CreateTokenRequest{Account: account})
	if err != nil {
		return nil, classifyError(err)
	}
	if resp.GetMeta() == nil {
		return nil, ErrUnavailable
	}
	return &Token{
		ID:        resp.GetMeta().GetId(),
		CreatedAt: resp.GetMeta().GetCreatedAt().AsTime(),
		Secret:    resp.GetSecret(),
	}, nil
}

func (c *TokenClient) DeleteToken(ctx context.Context, tokenID string) error {
	op, err := c.rpc.Delete(ctx, &pb.DeleteTokenRequest{TokenId: tokenID})
	if err != nil {
		if errors.Is(classifyError(err), ErrNotFound) {
			return nil
		}
		return classifyError(err)
	}
	if _, err := c.waitOperation(ctx, op.GetId()); err != nil {
		return fmt.Errorf("wait token deletion: %w", ErrUnavailable)
	}
	return nil
}
