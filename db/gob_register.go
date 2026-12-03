/*
	Copyright (C) 2024 - 2025  Pagefault Games

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU Affero General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU Affero General Public License for more details.

	You should have received a copy of the GNU Affero General Public License
	along with this program.  If not, see <http://www.gnu.org/licenses/>.
*/

package db

import "encoding/gob"

func init() {
	// The save data structs declare several fields as plain interface{}
	// (e.g. SystemSaveData.GameStats and SessionSaveData.Party/Arena/Trainer).
	// Request JSON is decoded into those fields, so their dynamic values are
	// map[string]any / []any (with float64/bool/string leaf values).
	// encoding/gob only encodes concrete values held in interface fields when
	// their concrete type is registered, otherwise Store*SaveData fails with
	// "gob: type not registered for interface". Register the JSON-derived
	// composite types once so the database save path round-trips real saves.
	gob.Register(map[string]any{})
	gob.Register([]any{})
}
