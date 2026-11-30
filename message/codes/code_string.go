package codes

import (
	"errors"
	"strconv"
)

var codeToString = map[Code]string{
	Empty:                 "Empty",
	GET:                   "GET",
	POST:                  "POST",
	PUT:                   "PUT",
	DELETE:                "DELETE",
	FETCH:                 "FETCH",
	PATCH:                 "PATCH",
	IPATCH:                "iPATCH",
	Created:               "Created",
	Deleted:               "Deleted",
	Valid:                 "Valid",
	Changed:               "Changed",
	Content:               "Content",
	BadRequest:            "BadRequest",
	Unauthorized:          "Unauthorized",
	BadOption:             "BadOption",
	Forbidden:             "Forbidden",
	NotFound:              "NotFound",
	MethodNotAllowed:      "MethodNotAllowed",
	NotAcceptable:         "NotAcceptable",
	Conflict:              "Conflict",
	PreconditionFailed:    "PreconditionFailed",
	RequestEntityTooLarge: "RequestEntityTooLarge",
	UnsupportedMediaType:  "UnsupportedMediaType",
	UnprocessableEntity:   "UnprocessableEntity",
	TooManyRequests:       "TooManyRequests",
	InternalServerError:   "InternalServerError",
	NotImplemented:        "NotImplemented",
	BadGateway:            "BadGateway",
	ServiceUnavailable:    "ServiceUnavailable",
	GatewayTimeout:        "GatewayTimeout",
	ProxyingNotSupported:  "ProxyingNotSupported",
	HopLimitReached:       "HopLimitReached",
	CSM:                   "Capabilities and Settings Messages",
	Ping:                  "Ping",
	Pong:                  "Pong",
	Release:               "Release",
	Abort:                 "Abort",
}

func (c Code) String() string {
	val, ok := codeToString[c]
	if ok {
		return val
	}
	return "Code(" + strconv.FormatInt(int64(c), 10) + ")"
}

func ToCode(v string) (Code, error) {
	for key, val := range codeToString {
		if v == val {
			return key, nil
		}
	}
	return 0, errors.New("not found")
}
