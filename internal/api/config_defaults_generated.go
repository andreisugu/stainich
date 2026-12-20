package api

// Generated from the Immich v3.4.2 OpenAPI document and extended for the v4.0.0
// DTO surface: every section the app's generated models require, with
// type-correct zero values. Handlers overlay the values this server runs with.

func w5AdminConfigDefaults() map[string]any {
	return map[string]any{
		"backup": map[string]any{
			"beta": false,
			"database": map[string]any{
				"cronExpression": "",
				"enabled":        false,
				"keepLastAmount": 0,
			},
		},
		"ffmpeg": map[string]any{
			"accel":               "nvenc",
			"accelDecode":         false,
			"acceptedAudioCodecs": []any{},
			"acceptedContainers":  []any{},
			"acceptedVideoCodecs": []any{},
			"bframes":             0,
			"cqMode":              "auto",
			"crf":                 0,
			"gopSize":             0,
			"maxBitrate":          "",
			"preferredHwDevice":   "",
			"preset":              "",
			"realtime": map[string]any{
				"enabled":     false,
				"resolutions": []any{},
				"videoCodecs": []any{},
			},
			"refs":             0,
			"targetAudioCodec": "mp3",
			"targetResolution": "",
			"targetVideoCodec": "h264",
			"temporalAQ":       false,
			"threads":          0,
			"tonemap":          "hable",
			"transcode":        "all",
			"twoPass":          false,
		},
		"image": map[string]any{
			"colorspace":      "srgb",
			"extractEmbedded": false,
			"fullsize": map[string]any{
				"enabled":     false,
				"effort":      0,
				"format":      "jpeg",
				"progressive": false,
				"quality":     0,
			},
			"preview": map[string]any{
				"effort":      0,
				"format":      "jpeg",
				"progressive": false,
				"quality":     0,
				"size":        0,
			},
			"thumbnail": map[string]any{
				"effort":      0,
				"format":      "jpeg",
				"progressive": false,
				"quality":     0,
				"size":        0,
			},
		},
		"integrityChecks": map[string]any{
			"checksumFiles": map[string]any{
				"cronExpression":  "",
				"enabled":         false,
				"percentageLimit": 0,
				"timeLimit":       0,
			},
			"missingFiles": map[string]any{
				"cronExpression": "",
				"enabled":        false,
			},
			"untrackedFiles": map[string]any{
				"cronExpression": "",
				"enabled":        false,
			},
		},
		"job": map[string]any{
			"backgroundTask": map[string]any{
				"concurrency": 0,
			},
			"editor": map[string]any{
				"concurrency": 0,
			},
			"faceDetection": map[string]any{
				"concurrency": 0,
			},
			"integrityCheck": map[string]any{
				"concurrency": 0,
			},
			"library": map[string]any{
				"concurrency": 0,
			},
			"metadataExtraction": map[string]any{
				"concurrency": 0,
			},
			"migration": map[string]any{
				"concurrency": 0,
			},
			"notifications": map[string]any{
				"concurrency": 0,
			},
			"ocr": map[string]any{
				"concurrency": 0,
			},
			"search": map[string]any{
				"concurrency": 0,
			},
			"sidecar": map[string]any{
				"concurrency": 0,
			},
			"smartSearch": map[string]any{
				"concurrency": 0,
			},
			"thumbnailGeneration": map[string]any{
				"concurrency": 0,
			},
			"videoConversion": map[string]any{
				"concurrency": 0,
			},
			"workflow": map[string]any{
				"concurrency": 0,
			},
		},
		"library": map[string]any{
			"scan": map[string]any{
				"cronExpression": "",
				"enabled":        false,
			},
			"watch": map[string]any{
				"enabled": false,
			},
		},
		"logging": map[string]any{
			"enabled": false,
			"level":   "verbose",
		},
		"machineLearning": map[string]any{
			"availabilityChecks": map[string]any{
				"enabled":  false,
				"interval": 0,
				"timeout":  0,
			},
			"clip": map[string]any{
				"enabled":   false,
				"modelName": "",
			},
			"duplicateDetection": map[string]any{
				"enabled":     false,
				"maxDistance": 0,
			},
			"enabled": false,
			"facialRecognition": map[string]any{
				"enabled":     false,
				"maxDistance": 0,
				"minFaces":    0,
				"minScore":    0,
				"modelName":   "",
			},
			"ocr": map[string]any{
				"enabled":             false,
				"maxResolution":       0,
				"minDetectionScore":   0,
				"minRecognitionScore": 0,
				"modelName":           "",
			},
			"urls": []any{},
		},
		"map": map[string]any{
			"darkStyle":  "",
			"enabled":    false,
			"lightStyle": "",
		},
		"metadata": map[string]any{
			"faces": map[string]any{
				"import": false,
			},
		},
		"newVersionCheck": map[string]any{
			"channel": "stable",
			"enabled": false,
		},
		"nightlyTasks": map[string]any{
			"clusterNewFaces":    false,
			"databaseCleanup":    false,
			"generateMemories":   false,
			"missingThumbnails":  false,
			"removeStaleUploads": false,
			"startTime":          "",
			"syncQuotaUsage":     false,
		},
		"notifications": map[string]any{
			"apprise": map[string]any{
				"configId": "", "enabled": false, "password": "", "timeout": 0,
				"url": "", "username": "",
			},
			"smtp": map[string]any{
				"enabled": false,
				"from":    "",
				"replyTo": "",
				"transport": map[string]any{
					"host":       "",
					"ignoreCert": false,
					"password":   "",
					"port":       0,
					"secure":     false,
					"username":   "",
				},
			},
		},
		"oauth": map[string]any{
			"accountManagementUrl":    "",
			"allowInsecureRequests":   false,
			"autoLaunch":              false,
			"autoRegister":            false,
			"buttonText":              "",
			"clientId":                "",
			"clientSecret":            "",
			"defaultStorageQuota":     0,
			"enabled":                 false,
			"endSessionEndpoint":      "",
			"issuerUrl":               "",
			"mobileOverrideEnabled":   false,
			"mobileRedirectUri":       "",
			"profileSigningAlgorithm": "",
			"prompt":                  "",
			"roleClaim":               "",
			"scope":                   "",
			"signingAlgorithm":        "",
			"storageLabelClaim":       "",
			"storageQuotaClaim":       "",
			"timeout":                 0,
			"tokenEndpointAuthMethod": "client_secret_post",
		},
		"passkey": map[string]any{
			"additionalDomains": []any{},
			"domain":            "",
			"enabled":           false,
		},
		"passwordLogin": map[string]any{
			"enabled": false,
		},
		"reverseGeocoding": map[string]any{
			"enabled": false,
		},
		"server": map[string]any{
			"externalDomain":   "",
			"loginPageMessage": "",
			"publicUsers":      false,
		},
		"storageTemplate": map[string]any{
			"enabled":                 false,
			"hashVerificationEnabled": false,
			"template":                "",
		},
		"templates": map[string]any{
			"email": map[string]any{
				"albumInviteTemplate": "",
				"albumUpdateTemplate": "",
				"welcomeTemplate":     "",
			},
		},
		"theme": map[string]any{
			"customCss": "",
		},
		"trash": map[string]any{
			"days":    0,
			"enabled": false,
		},
		"upload": map[string]any{
			"enabled": false, "maxSize": 0,
			"maxAge": 0, "maxAppendSize": nil, "minAppendSize": nil, "minSize": 0,
		},
		"user": map[string]any{
			"deleteDelay": 0,
		},
	}
}

func w5UserConfigDefaults() map[string]any {
	return map[string]any{
		"ffmpeg": map[string]any{
			"realtime": map[string]any{
				"enabled":     false,
				"resolutions": []any{},
				"videoCodecs": []any{},
			},
		},
		"image": map[string]any{
			"fullsize": map[string]any{
				"enabled": false,
			},
			"preview": map[string]any{
				"size": 0,
			},
			"thumbnail": map[string]any{
				"size": 0,
			},
		},
		"machineLearning": map[string]any{
			"clip": map[string]any{
				"enabled": false,
			},
			"duplicateDetection": map[string]any{
				"enabled": false,
			},
			"enabled": false,
			"facialRecognition": map[string]any{
				"enabled":  false,
				"minFaces": 0,
			},
			"ocr": map[string]any{
				"enabled": false,
			},
		},
		"map": map[string]any{
			"darkStyle":  "",
			"enabled":    false,
			"lightStyle": "",
		},
		"notifications": map[string]any{
			"apprise": map[string]any{"enabled": false},
			"smtp": map[string]any{
				"enabled": false,
			},
		},
		"oauth": map[string]any{
			"accountManagementUrl": "",
			"autoLaunch":           false,
			"buttonText":           "",
			"enabled":              false,
		},
		"passkey": map[string]any{
			"enabled": false,
		},
		"passwordLogin": map[string]any{
			"enabled": false,
		},
		"reverseGeocoding": map[string]any{
			"enabled": false,
		},
		"server": map[string]any{
			"externalDomain":   "",
			"loginPageMessage": "",
			"publicUsers":      false,
		},
		"trash": map[string]any{
			"days":    0,
			"enabled": false,
		},
		"user": map[string]any{
			"deleteDelay": 0,
		},
	}
}

func w5PublicConfigDefaults() map[string]any {
	return map[string]any{
		"ffmpeg": map[string]any{
			"realtime": map[string]any{
				"enabled": false,
			},
		},
		"map": map[string]any{
			"darkStyle":  "",
			"enabled":    false,
			"lightStyle": "",
		},
		"oauth": map[string]any{
			"autoLaunch": false,
			"buttonText": "",
			"enabled":    false,
		},
		"passkey": map[string]any{
			"enabled": false,
		},
		"passwordLogin": map[string]any{
			"enabled": false,
		},
		"server": map[string]any{
			"loginPageMessage": "",
		},
	}
}

func w5StorageTemplateOptions() map[string]any {
	return map[string]any{
		"dayOptions":    []any{},
		"hourOptions":   []any{},
		"minuteOptions": []any{},
		"monthOptions":  []any{},
		"presetOptions": []any{},
		"secondOptions": []any{},
		"weekOptions":   []any{},
		"yearOptions":   []any{},
	}
}
