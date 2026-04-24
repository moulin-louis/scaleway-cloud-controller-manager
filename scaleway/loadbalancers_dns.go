package scaleway

import (
	"context"
	"fmt"
	"strings"

	scwdomain "github.com/scaleway/scaleway-sdk-go/api/domain/v2beta1"
	scwlb "github.com/scaleway/scaleway-sdk-go/api/lb/v1"
	"github.com/scaleway/scaleway-sdk-go/scw"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

// reconcileDNSAndCert ensures DNS records and TLS certificates match the service's annotations.
// It returns the managed certificate ID to attach to frontends, or "" if none.
func (l *loadbalancers) reconcileDNSAndCert(ctx context.Context, service *v1.Service, lb *scwlb.LB) (string, error) {
	if fqdn := getDNSName(service); fqdn != "" {
		lbIP := getLBPublicIP(lb)
		if lbIP == "" {
			klog.Warningf("service %s/%s has annotation %s but LB has no public IP, skipping DNS reconciliation",
				service.Namespace, service.Name, serviceAnnotationLoadBalancerDNSName)
		} else {
			if err := l.ensureDNSRecord(ctx, service, lbIP); err != nil {
				return "", fmt.Errorf("failed to ensure DNS record for %s: %w", fqdn, err)
			}
		}
	}

	return l.ensureManagedCertificate(ctx, service, lb)
}

// ensureDNSRecord creates or updates an A record in Scaleway DNS pointing to lbIP.
func (l *loadbalancers) ensureDNSRecord(ctx context.Context, service *v1.Service, lbIP string) error {
	fqdn := getDNSName(service)

	zone, recordName, err := l.findDNSZone(ctx, service, fqdn)
	if err != nil {
		return fmt.Errorf("could not resolve DNS zone for %q: %w", fqdn, err)
	}

	resp, err := l.domain.ListDNSZoneRecords(&scwdomain.ListDNSZoneRecordsRequest{
		DNSZone: zone,
		Name:    recordName,
		Type:    scwdomain.RecordTypeA,
	}, scw.WithAllPages())
	if err != nil {
		return fmt.Errorf("failed to list DNS records in zone %q: %w", zone, err)
	}

	if len(resp.Records) > 0 {
		if resp.Records[0].Data == lbIP {
			klog.V(4).Infof("DNS A record %s -> %s already up to date", fqdn, lbIP)
			return nil
		}
		// Update existing record to new IP
		klog.V(3).Infof("updating DNS A record %s: %s -> %s", fqdn, resp.Records[0].Data, lbIP)
		_, err = l.domain.UpdateDNSZoneRecords(&scwdomain.UpdateDNSZoneRecordsRequest{
			DNSZone: zone,
			Changes: []*scwdomain.RecordChange{
				{Set: &scwdomain.RecordChangeSet{
					IDFields: &scwdomain.RecordIdentifier{
						Name: recordName,
						Type: scwdomain.RecordTypeA,
					},
					Records: []*scwdomain.Record{
						{Name: recordName, Type: scwdomain.RecordTypeA, Data: lbIP, TTL: 300},
					},
				}},
			},
		})
		return err
	}

	// No existing record — create one
	klog.V(3).Infof("creating DNS A record %s -> %s in zone %s", fqdn, lbIP, zone)
	_, err = l.domain.UpdateDNSZoneRecords(&scwdomain.UpdateDNSZoneRecordsRequest{
		DNSZone: zone,
		Changes: []*scwdomain.RecordChange{
			{Add: &scwdomain.RecordChangeAdd{
				Records: []*scwdomain.Record{
					{Name: recordName, Type: scwdomain.RecordTypeA, Data: lbIP, TTL: 300},
				},
			}},
		},
	})
	return err
}

// deleteDNSRecord removes the A record for the service's DNS name annotation.
func (l *loadbalancers) deleteDNSRecord(ctx context.Context, service *v1.Service) error {
	fqdn := getDNSName(service)

	zone, recordName, err := l.findDNSZone(ctx, service, fqdn)
	if err != nil {
		return fmt.Errorf("could not resolve DNS zone for %q: %w", fqdn, err)
	}

	resp, err := l.domain.ListDNSZoneRecords(&scwdomain.ListDNSZoneRecordsRequest{
		DNSZone: zone,
		Name:    recordName,
		Type:    scwdomain.RecordTypeA,
	}, scw.WithAllPages())
	if err != nil {
		return fmt.Errorf("failed to list DNS records in zone %q: %w", zone, err)
	}

	if len(resp.Records) == 0 {
		klog.V(4).Infof("DNS A record for %s not found, nothing to delete", fqdn)
		return nil
	}

	klog.V(3).Infof("deleting DNS A record %s from zone %s", fqdn, zone)
	_, err = l.domain.UpdateDNSZoneRecords(&scwdomain.UpdateDNSZoneRecordsRequest{
		DNSZone: zone,
		Changes: []*scwdomain.RecordChange{
			{Delete: &scwdomain.RecordChangeDelete{
				IDFields: &scwdomain.RecordIdentifier{
					Name: recordName,
					Type: scwdomain.RecordTypeA,
				},
			}},
		},
	})
	return err
}

// findDNSZone resolves the zone name and the in-zone record name for fqdn.
// Uses the dns-zone annotation override if set, otherwise queries ListDNSZones.
func (l *loadbalancers) findDNSZone(ctx context.Context, service *v1.Service, fqdn string) (zone, recordName string, err error) {
	if zoneOverride := getDNSZoneOverride(service); zoneOverride != "" {
		suffix := "." + zoneOverride
		if !strings.HasSuffix(fqdn, suffix) {
			return "", "", fmt.Errorf("FQDN %q does not end with zone %q", fqdn, zoneOverride)
		}
		return zoneOverride, strings.TrimSuffix(fqdn, suffix), nil
	}

	projectID := getDNSProjectID(service, l.dnsProjectID)
	labels := strings.Split(fqdn, ".")
	if len(labels) < 2 {
		return "", "", fmt.Errorf("invalid FQDN %q", fqdn)
	}

	// Walk from the most specific sub-zone to the root zone.
	// For "a.b.example.com": try "b.example.com", then "example.com".
	for i := 1; i < len(labels); i++ {
		candidate := strings.Join(labels[i:], ".")
		found, err := l.checkDNSZoneExists(candidate, projectID)
		if err != nil {
			return "", "", err
		}
		if found {
			return candidate, strings.Join(labels[:i], "."), nil
		}
	}

	return "", "", fmt.Errorf("no Scaleway DNS zone found for FQDN %q (project: %q)", fqdn, projectID)
}

// checkDNSZoneExists returns true if zone exists in the Scaleway account.
func (l *loadbalancers) checkDNSZoneExists(zone, projectID string) (bool, error) {
	req := &scwdomain.ListDNSZonesRequest{
		DNSZones: []string{zone},
	}
	if projectID != "" {
		req.ProjectID = &projectID
	}
	resp, err := l.domain.ListDNSZones(req)
	if err != nil {
		return false, fmt.Errorf("failed to list DNS zones: %w", err)
	}
	return resp.TotalCount > 0, nil
}

// ensureManagedCertificate ensures a Let's Encrypt certificate named "k8s-<uid>-dns" exists on the LB.
// Returns the certificate ID (which may still be pending validation), or "" if the annotation is not set.
func (l *loadbalancers) ensureManagedCertificate(ctx context.Context, service *v1.Service, lb *scwlb.LB) (string, error) {
	enabled, err := isTLSFromDNSEnabled(service)
	if err != nil {
		return "", fmt.Errorf("invalid value for annotation %s: %w", serviceAnnotationLoadBalancerTLSFromDNS, err)
	}
	if !enabled {
		return "", nil
	}

	fqdn := getDNSName(service)
	if fqdn == "" {
		return "", fmt.Errorf("annotation %s requires %s to be set",
			serviceAnnotationLoadBalancerTLSFromDNS, serviceAnnotationLoadBalancerDNSName)
	}

	if len(lb.IP) == 0 {
		return "", fmt.Errorf("cannot provision Let's Encrypt certificate for %s: LB %s has no public IP (private LBs not supported)",
			fqdn, lb.ID)
	}

	certName := fmt.Sprintf("k8s-%s-dns", service.UID)

	listResp, err := l.api.ListCertificates(&scwlb.ZonedAPIListCertificatesRequest{
		Zone: lb.Zone,
		LBID: lb.ID,
		Name: &certName,
	}, scw.WithAllPages())
	if err != nil {
		return "", fmt.Errorf("failed to list certificates for LB %s: %w", lb.ID, err)
	}

	for _, cert := range listResp.Certificates {
		if cert.Name != certName {
			continue
		}
		if cert.CommonName != fqdn {
			// FQDN annotation changed — delete the stale cert and recreate for the new domain.
			klog.V(3).Infof("managed TLS certificate %s covers %q but service now uses %q, deleting stale cert", cert.ID, cert.CommonName, fqdn)
			if err := l.api.DeleteCertificate(&scwlb.ZonedAPIDeleteCertificateRequest{
				Zone:          lb.Zone,
				CertificateID: cert.ID,
			}); err != nil {
				return "", fmt.Errorf("failed to delete stale certificate %s: %w", cert.ID, err)
			}
			break
		}
		switch cert.Status {
		case scwlb.CertificateStatusReady:
			klog.V(4).Infof("managed TLS certificate %s for %s is ready", cert.ID, fqdn)
			return cert.ID, nil
		case scwlb.CertificateStatusPending:
			klog.V(4).Infof("managed TLS certificate %s for %s is pending Let's Encrypt validation", cert.ID, fqdn)
			return cert.ID, nil
		case scwlb.CertificateStatusError:
			details := "unknown error"
			if cert.StatusDetails != nil {
				details = *cert.StatusDetails
			}
			klog.Warningf("managed TLS certificate %s for %s is in error state (%s), deleting and recreating", cert.ID, fqdn, details)
			if err := l.api.DeleteCertificate(&scwlb.ZonedAPIDeleteCertificateRequest{
				Zone:          lb.Zone,
				CertificateID: cert.ID,
			}); err != nil {
				return "", fmt.Errorf("failed to delete errored certificate %s: %w", cert.ID, err)
			}
		}
	}

	klog.V(3).Infof("creating Let's Encrypt certificate %q for %s on LB %s", certName, fqdn, lb.ID)
	cert, err := l.api.CreateCertificate(&scwlb.ZonedAPICreateCertificateRequest{
		Zone: lb.Zone,
		LBID: lb.ID,
		Name: certName,
		Letsencrypt: &scwlb.CreateCertificateRequestLetsencryptConfig{
			CommonName: fqdn,
		},
	})
	if err != nil {
		return "", fmt.Errorf("failed to create Let's Encrypt certificate for %s: %w", fqdn, err)
	}

	klog.V(3).Infof("created Let's Encrypt certificate %s (status: %s) for %s", cert.ID, cert.Status, fqdn)
	return cert.ID, nil
}

// deleteManagedCertificate deletes the auto-managed Let's Encrypt certificate for the service if it exists.
func (l *loadbalancers) deleteManagedCertificate(ctx context.Context, service *v1.Service, lb *scwlb.LB) error {
	certName := fmt.Sprintf("k8s-%s-dns", service.UID)

	listResp, err := l.api.ListCertificates(&scwlb.ZonedAPIListCertificatesRequest{
		Zone: lb.Zone,
		LBID: lb.ID,
		Name: &certName,
	}, scw.WithAllPages())
	if err != nil {
		return fmt.Errorf("failed to list certificates for LB %s: %w", lb.ID, err)
	}

	for _, cert := range listResp.Certificates {
		if cert.Name != certName {
			continue
		}
		klog.V(3).Infof("deleting managed TLS certificate %s from LB %s", cert.ID, lb.ID)
		if err := l.api.DeleteCertificate(&scwlb.ZonedAPIDeleteCertificateRequest{
			Zone:          lb.Zone,
			CertificateID: cert.ID,
		}); err != nil {
			return fmt.Errorf("failed to delete certificate %s: %w", cert.ID, err)
		}
	}

	return nil
}

// getLBPublicIP returns the first IP address of the LB, or "" if none.
func getLBPublicIP(lb *scwlb.LB) string {
	for _, ip := range lb.IP {
		if ip != nil && ip.IPAddress != "" {
			return ip.IPAddress
		}
	}
	return ""
}
