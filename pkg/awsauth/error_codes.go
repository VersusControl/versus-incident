package awsauth

import "strings"

// knownCodes are the AWS error codes Versus tells apart, by their lower-case
// spelling. AWS spells some codes in more than one case (EC2 answers
// InvalidNetworkInterfaceID.NotFound beside InvalidNetworkInterfaceId.Malformed),
// so a code is matched in any case: a denial or a throttle answered in an
// unexpected case is still a denial or a throttle.
var knownCodes = map[string]string{}

func init() {
	for _, code := range []string{
		// Throttling and time.
		"Throttling", "ThrottlingException", "RequestLimitExceeded", "TooManyRequestsException", "SlowDown", "RequestThrottled",
		"RequestThrottledException", "PriorRequestNotComplete", "LimitExceededException", "RequestTimeout", "RequestTimeoutException",
		// Denials.
		"AccessDenied", "AccessDeniedException", "UnauthorizedOperation", "AuthorizationError", "AuthorizationErrorException",
		"NotAuthorized", "Forbidden", "UnauthorizedException", "SubscriptionRequiredException",
		// Regions and endpoints.
		"OptInRequired", "RegionDisabledException", "RegionDisabled", "UnsupportedAPIEndpointException", "RegionNotSupportedException",
		"UnsupportedOperation", "InvalidAction",
		// Credentials.
		"ExpiredToken", "ExpiredTokenException", "InvalidClientTokenId", "UnrecognizedClientException", "MissingAuthenticationToken",
		"MissingAuthenticationTokenException", "NoCredentialProviders", "SignatureDoesNotMatch", "IncompleteSignature",
		"InvalidAccessKeyId", "AuthFailure", "RequestExpired",
		// Requests and answers that are data.
		"InvalidParameterValue", "ValidationError", "InvalidInput", "InvalidParameterException", "ValidationException",
		"DataUnavailableException", "NoSuchResourceException", "InvalidAccessException", "ResourceNotFoundException",
		"NotFoundException", "ServerSideEncryptionConfigurationNotFoundError", "ReportInProgress", "ReportExpired",
		"ReportNotPresent", "NoSuchBucketPolicy", "NoSuchPublicAccessBlockConfiguration", "NoSuchTagSet",
		"NoSuchWebsiteConfiguration", "NoSuchEntity", "RepositoryPolicyNotFoundException", "AWSOrganizationsNotInUseException",
		// IDs EC2 refuses: spelled "ID" for NotFound and "Id" for Malformed.
		"InvalidNetworkInterfaceID.NotFound", "InvalidNetworkInterfaceId.Malformed", "InvalidPrefixListID.NotFound",
		"InvalidPrefixListId.Malformed",
	} {
		knownCodes[strings.ToLower(code)] = code
	}
}

// KnownCode is an AWS error code in the spelling Versus matches it by,
// whatever case AWS answered it in. A code Versus does not tell apart is
// returned as it came.
func KnownCode(code string) string {
	if known, ok := knownCodes[strings.ToLower(code)]; ok {
		return known
	}
	return code
}
