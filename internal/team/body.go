package team

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/labstack/echo/v4"
)

// MsgBadBody is the refusal of a body that is not a JSON object.
const MsgBadBody = "body must be a JSON object"

// ReadObject reads the request's body as a JSON object and returns its
// fields, for the endpoints of other packages. A body that is not a JSON
// object answers 400 MsgBadBody; a body over the server's size limit is
// returned as apikit's *http.MaxBytesError, which apikit answers 413.
func ReadObject(c echo.Context) (map[string]json.RawMessage, error) {
	body, err := io.ReadAll(c.Request().Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, err
		}
		return nil, echo.NewHTTPError(http.StatusBadRequest, MsgBadBody)
	}
	var fields map[string]json.RawMessage
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(trimmed, &fields) != nil {
		return nil, echo.NewHTTPError(http.StatusBadRequest, MsgBadBody)
	}
	return fields, nil
}
