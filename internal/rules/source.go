package rules

import (
	"github.com/ilyxenc/rattle/internal/database"
	"github.com/ilyxenc/rattle/internal/models"
	"gorm.io/gorm"
)

// GormSource loads the raw rule data (filtering mode, container rules and log
// patterns) from the database in a single read-only transaction, so the three
// rule sets are consistent with each other
func GormSource() (Data, error) {
	var data Data

	err := database.DB.Transaction(func(tx *gorm.DB) error {
		var mode models.Mode
		if err := tx.First(&mode).Error; err != nil {
			return err
		}
		data.Mode = mode.Value

		if err := tx.Find(&data.Containers).Error; err != nil {
			return err
		}

		if err := tx.Find(&data.Logs).Error; err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return Data{}, err
	}

	return data, nil
}
