package install

// SendProvisionedInstallConversions attempts deep callbacks after either
// committed signal. Atomic claims require both installation and new-Agent
// provision for the same ref.
func SendProvisionedInstallConversions(ref string) {
	if ref == "" {
		return
	}
	fireXHSCallback(ref, EventInstall)
	fireXingtuCallback(ref, "1")
	fireOceanengineCallbacks(ref, oceanengineEventCustomerEffective)
	fireBilibiliCallback(ref, bilibiliEventClueValid)
	fireXAdsInstallCallback(ref)
	fireGoogleAdsInstallCallback(ref)
	fireMetaCallback(ref, metaInstallEvent)
}

func (t *Token) provisionedInstallAt() int64 {
	return max(t.ReportedAt, t.ProvisionedAt)
}
