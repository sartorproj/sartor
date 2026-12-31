/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package apiv2

import "context"

// Where messages about alerts go.

func (h *handler) ListAlertRoutes(context.Context, ListAlertRoutesRequestObject) (ListAlertRoutesResponseObject, error) {
	return nil, notYet
}

func (h *handler) GetAlertRoute(context.Context, GetAlertRouteRequestObject) (GetAlertRouteResponseObject, error) {
	return nil, notYet
}

func (h *handler) PutAlertRoute(context.Context, PutAlertRouteRequestObject) (PutAlertRouteResponseObject, error) {
	return nil, notYet
}

func (h *handler) DeleteAlertRoute(context.Context, DeleteAlertRouteRequestObject) (DeleteAlertRouteResponseObject, error) {
	return nil, notYet
}

func (h *handler) TestAlertRoute(context.Context, TestAlertRouteRequestObject) (TestAlertRouteResponseObject, error) {
	return nil, notYet
}
