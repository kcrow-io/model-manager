package controller

// The controller creates per-Job, resource-name scoped tool identities.
// Tools never share this ServiceAccount or its cross-namespace permissions.
// +kubebuilder:rbac:groups=models.modelmanager.io,resources=modelartifacts;modeldeploys;modeltests,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=models.modelmanager.io,resources=modelartifacts/status;modeldeploys/status;modeltests/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=models.modelmanager.io,resources=modelartifacts/finalizers;modeldeploys/finalizers;modeltests/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups="",resources=pods/log,verbs=get
// +kubebuilder:rbac:groups="",resources=services;persistentvolumeclaims;configmaps;serviceaccounts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
