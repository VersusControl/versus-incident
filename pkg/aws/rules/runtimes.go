package rules

import "time"

// LambdaRuntimeTableAsOf is when LambdaRuntimeDeprecations was last checked
// against AWS's runtime pages. A runtime added after it is not in the table
// and reads unknown, never supported.
const LambdaRuntimeTableAsOf = "2026-11-29"

func day(value string) time.Time {
	at, err := time.Parse("2006-01-02", value)
	if err != nil {
		panic("rules: bad runtime date " + value)
	}
	return at
}

// LambdaRuntimeDeprecations is the day AWS deprecates each Lambda runtime:
// from then on it gets no security patches, and later functions on it can
// no longer be created or updated. Every date is the "Deprecation date"
// column of AWS's two tables, checked on 2026-11-29:
//   - supported runtimes:
//     https://docs.aws.amazon.com/lambda/latest/dg/lambda-runtimes.html
//   - deprecated runtimes:
//     https://docs.aws.amazon.com/lambda/latest/dg/runtime-support-policy.html
//
// A runtime neither table lists reads unknown.
var LambdaRuntimeDeprecations = map[string]time.Time{
	// Supported runtimes.
	"nodejs26.x":      day("2029-04-30"),
	"nodejs24.x":      day("2028-04-30"),
	"nodejs22.x":      day("2027-05-30"),
	"python3.15":      day("2029-06-30"),
	"python3.14":      day("2029-06-30"),
	"python3.13":      day("2029-06-30"),
	"python3.12":      day("2028-10-31"),
	"python3.11":      day("2027-06-30"),
	"java25":          day("2029-06-30"),
	"java21":          day("2029-06-30"),
	"java17.al2023":   day("2029-06-30"),
	"java11.al2023":   day("2029-06-30"),
	"java8.al2023":    day("2029-06-30"),
	"java17":          day("2027-06-30"),
	"java11":          day("2027-06-30"),
	"java8.al2":       day("2027-06-30"),
	"dotnet10":        day("2028-11-14"),
	"ruby4.0":         day("2029-03-31"),
	"ruby3.4":         day("2028-03-31"),
	"ruby3.3":         day("2027-03-31"),
	"provided.al2023": day("2029-06-30"),

	// Deprecated runtimes.
	"dotnet8":        day("2026-11-10"),
	"dotnet9":        day("2026-11-10"),
	"python3.10":     day("2026-10-31"),
	"provided.al2":   day("2026-07-31"),
	"nodejs20.x":     day("2026-04-30"),
	"ruby3.2":        day("2026-03-31"),
	"python3.9":      day("2025-12-15"),
	"nodejs18.x":     day("2025-09-01"),
	"dotnet6":        day("2024-12-20"),
	"python3.8":      day("2024-10-14"),
	"nodejs16.x":     day("2024-06-12"),
	"dotnet7":        day("2024-05-14"),
	"java8":          day("2024-01-08"),
	"go1.x":          day("2024-01-08"),
	"provided":       day("2024-01-08"),
	"ruby2.7":        day("2023-12-07"),
	"nodejs14.x":     day("2023-12-04"),
	"python3.7":      day("2023-12-04"),
	"dotnetcore3.1":  day("2023-04-03"),
	"nodejs12.x":     day("2023-03-31"),
	"python3.6":      day("2022-07-18"),
	"dotnet5.0":      day("2022-05-10"),
	"dotnetcore2.1":  day("2022-01-05"),
	"nodejs10.x":     day("2021-07-30"),
	"ruby2.5":        day("2021-07-30"),
	"python2.7":      day("2021-07-15"),
	"nodejs8.10":     day("2020-03-06"),
	"nodejs4.3":      day("2020-03-05"),
	"nodejs4.3-edge": day("2020-03-05"),
	"nodejs6.10":     day("2019-08-12"),
	"dotnetcore1.0":  day("2019-06-27"),
	"dotnetcore2.0":  day("2019-05-30"),
	"nodejs":         day("2016-08-30"),
}
