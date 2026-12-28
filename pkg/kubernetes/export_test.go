package kubernetes

// LogIssueAlertDelivery lets tests outside the package see how the end of an
// issue alert run is logged.
func (service *Service) LogIssueAlertDelivery(err error) { service.logIssueAlertDelivery(err) }
