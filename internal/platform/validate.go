package platform

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"reflect"
	"strings"

	"github.com/go-playground/validator/v10"
)

const maxRequestBody = 1 << 20

var requestValidator = newRequestValidator()

func newRequestValidator() *validator.Validate {
	v := validator.New()
	emailValidator := validator.New()
	v.RegisterValidation("emailtrim", func(field validator.FieldLevel) bool {
		return emailValidator.Var(strings.TrimSpace(field.Field().String()), "email") == nil
	})
	v.RegisterValidation("bcryptmax", func(field validator.FieldLevel) bool {
		return len(field.Field().String()) <= 72
	})
	return v
}

func DecodeAndValidate(w http.ResponseWriter, r *http.Request, dst any) error {
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		return UnsupportedMediaType()
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return PayloadTooLarge()
		}
		return BadRequest()
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return PayloadTooLarge()
		}
		return BadRequest()
	}
	if err := requestValidator.Struct(dst); err != nil {
		var validationErrs validator.ValidationErrors
		if errors.As(err, &validationErrs) {
			fields := make(map[string]string, len(validationErrs))
			for _, fieldErr := range validationErrs {
				fields[jsonFieldName(dst, fieldErr)] = validationMessage(fieldErr)
			}
			return Validation(map[string]any{"fields": fields})
		}
		return BadRequest()
	}
	return nil
}

func jsonFieldName(dst any, fieldErr validator.FieldError) string {
	field := fieldErr.StructField()
	structType := reflect.TypeOf(dst)
	if structType.Kind() == reflect.Pointer {
		structType = structType.Elem()
	}
	if structField, ok := structType.FieldByName(field); ok {
		if name := strings.Split(structField.Tag.Get("json"), ",")[0]; name != "" && name != "-" {
			return name
		}
	}
	return field
}

func validationMessage(fieldErr validator.FieldError) string {
	switch fieldErr.Tag() {
	case "email":
		return "must be a valid email"
	case "emailtrim":
		return "must be a valid email"
	case "required":
		return "is required"
	case "min":
		return "must be at least " + fieldErr.Param() + " characters"
	case "max", "bcryptmax":
		return "must be at most 72 characters"
	case "gte":
		return "must be at least " + fieldErr.Param()
	case "lte":
		return "must be at most " + fieldErr.Param()
	case "oneof":
		return "must be one of " + strings.ReplaceAll(fieldErr.Param(), " ", ", ")
	case "required_if":
		return "is required for this role"
	default:
		return "is invalid"
	}
}
