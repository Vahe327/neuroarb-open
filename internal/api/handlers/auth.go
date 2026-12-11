package handlers

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"neuroarb/internal/api/auth"
	"neuroarb/internal/config"
	"neuroarb/internal/models"
	"neuroarb/internal/storage/postgres"
	"neuroarb/pkg/logger"
)

// AuthHandler handles authentication endpoints
type AuthHandler struct {
	jwtService        *auth.JWTService
	userService       *auth.UserService
	allowRegistration bool
}

// NewAuthHandler creates a new auth handler from PostgreSQL client and config
func NewAuthHandler(pgClient *postgres.Client, cfg *config.Config) *AuthHandler {
	if pgClient == nil {
		logger.Warn("AUTH: pgClient is nil, auth handler will be non-functional")
		return &AuthHandler{}
	}
	if cfg == nil {
		logger.Warn("AUTH: config is nil, auth handler will be non-functional")
		return &AuthHandler{}
	}

	// Get JWT secret from config
	jwtSecret := cfg.GetJWTSecret()
	jwtService := auth.NewJWTService(jwtSecret)

	// Create user storage and service
	userStorage, err := pgClient.GetUserStorage()
	if err != nil {
		logger.Error("AUTH: failed to get user storage",
			logger.Err(err),
		)
		return &AuthHandler{jwtService: jwtService}
	}

	userService := auth.NewUserService(userStorage)
	logger.Info("AUTH: handler initialized successfully with user service")

	return &AuthHandler{
		jwtService:        jwtService,
		userService:       userService,
		allowRegistration: registrationEnabled(cfg.API.AllowRegistration),
	}
}

// Login handles user login
// POST /api/v1/auth/login
func (h *AuthHandler) Login(c *gin.Context) {
	// Check if services are available
	if h.userService == nil || h.jwtService == nil {
		c.JSON(http.StatusServiceUnavailable, models.Response{
			Success: false,
			Error:   "Authentication service is not configured. Please check database connection.",
			Code:    "SERVICE_UNAVAILABLE",
			Time:    time.Now(),
		})
		return
	}

	var req models.LoginRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.Response{
			Success: false,
			Error:   "Invalid request: " + err.Error(),
			Code:    "INVALID_REQUEST",
			Time:    time.Now(),
		})
		return
	}

	// Validate credentials
	user, err := h.userService.ValidateCredentials(c.Request.Context(), req.Email, req.Password)
	if err != nil {
		c.JSON(http.StatusUnauthorized, models.Response{
			Success: false,
			Error:   "Invalid email or password",
			Code:    "INVALID_CREDENTIALS",
			Time:    time.Now(),
		})
		return
	}

	// Generate tokens
	accessToken, err := h.jwtService.GenerateAccessToken(user.ID, user.Email)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to generate token",
			Code:    "TOKEN_ERROR",
			Time:    time.Now(),
		})
		return
	}

	refreshToken, err := h.jwtService.GenerateRefreshToken(user.ID, user.Email)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to generate refresh token",
			Code:    "TOKEN_ERROR",
			Time:    time.Now(),
		})
		return
	}

	// Create session
	_, err = h.userService.CreateSession(c.Request.Context(), user.ID, refreshToken, time.Now().Add(7*24*time.Hour))
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to create session",
			Code:    "SESSION_ERROR",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: models.AuthResponse{
			Token: accessToken,
			User: &models.User{
				ID:        user.ID,
				Email:     user.Email,
				CreatedAt: user.CreatedAt,
			},
		},
		Time: time.Now(),
	})
}

// Register handles user registration
// POST /api/v1/auth/register
func (h *AuthHandler) Register(c *gin.Context) {
	// Check if services are available
	if h.userService == nil || h.jwtService == nil {
		c.JSON(http.StatusServiceUnavailable, models.Response{
			Success: false,
			Error:   "Authentication service is not configured. Please check database connection.",
			Code:    "SERVICE_UNAVAILABLE",
			Time:    time.Now(),
		})
		return
	}

	var req models.RegisterRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.Response{
			Success: false,
			Error:   "Invalid request: " + err.Error(),
			Code:    "INVALID_REQUEST",
			Time:    time.Now(),
		})
		return
	}

	// Create user
	user, err := h.userService.RegisterUser(c.Request.Context(), req.Email, req.Password, h.allowRegistration)
	if err != nil {
		if err == auth.ErrRegistrationClosed {
			c.JSON(http.StatusForbidden, models.Response{
				Success: false,
				Error:   "Registration is closed",
				Code:    "REGISTRATION_CLOSED",
				Time:    time.Now(),
			})
			return
		}
		if err == auth.ErrUserAlreadyExists {
			c.JSON(http.StatusConflict, models.Response{
				Success: false,
				Error:   "User with this email already exists",
				Code:    "USER_EXISTS",
				Time:    time.Now(),
			})
			return
		}
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to create user",
			Code:    "CREATE_ERROR",
			Time:    time.Now(),
		})
		return
	}

	// Generate tokens
	accessToken, err := h.jwtService.GenerateAccessToken(user.ID, user.Email)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to generate token",
			Code:    "TOKEN_ERROR",
			Time:    time.Now(),
		})
		return
	}

	refreshToken, err := h.jwtService.GenerateRefreshToken(user.ID, user.Email)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to generate refresh token",
			Code:    "TOKEN_ERROR",
			Time:    time.Now(),
		})
		return
	}

	// Create session
	_, err = h.userService.CreateSession(c.Request.Context(), user.ID, refreshToken, time.Now().Add(7*24*time.Hour))
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to create session",
			Code:    "SESSION_ERROR",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusCreated, models.Response{
		Success: true,
		Data: models.AuthResponse{
			Token: accessToken,
			User: &models.User{
				ID:        user.ID,
				Email:     user.Email,
				CreatedAt: user.CreatedAt,
			},
		},
		Time: time.Now(),
	})
}

// Logout handles user logout
// POST /api/v1/auth/logout
func (h *AuthHandler) Logout(c *gin.Context) {
	userID, exists := c.Get("userID")
	if !exists {
		c.JSON(http.StatusUnauthorized, models.Response{
			Success: false,
			Error:   "Not authenticated",
			Code:    "UNAUTHORIZED",
			Time:    time.Now(),
		})
		return
	}

	// Delete all user sessions
	userIDStr, ok := userID.(string)
	if !ok {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Invalid user ID type in context",
			Code:    "INTERNAL_ERROR",
			Time:    time.Now(),
		})
		return
	}
	err := h.userService.DeleteUserSessions(c.Request.Context(), userIDStr)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to logout",
			Code:    "LOGOUT_ERROR",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Time:    time.Now(),
	})
}

// Me returns current user info
// GET /api/v1/auth/me
func (h *AuthHandler) Me(c *gin.Context) {
	userID, exists := c.Get("userID")
	if !exists {
		c.JSON(http.StatusUnauthorized, models.Response{
			Success: false,
			Error:   "Not authenticated",
			Code:    "UNAUTHORIZED",
			Time:    time.Now(),
		})
		return
	}

	userIDStr, ok := userID.(string)
	if !ok {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Invalid user ID type in context",
			Code:    "INTERNAL_ERROR",
			Time:    time.Now(),
		})
		return
	}
	user, err := h.userService.GetUserByID(c.Request.Context(), userIDStr)
	if err != nil {
		c.JSON(http.StatusNotFound, models.Response{
			Success: false,
			Error:   "User not found",
			Code:    "NOT_FOUND",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"user": &models.User{
				ID:        user.ID,
				Email:     user.Email,
				CreatedAt: user.CreatedAt,
			},
		},
		Time: time.Now(),
	})
}

// Refresh refreshes access token
// POST /api/v1/auth/refresh
func (h *AuthHandler) Refresh(c *gin.Context) {
	// Get token from Authorization header
	authHeader := c.GetHeader("Authorization")
	if authHeader == "" {
		c.JSON(http.StatusUnauthorized, models.Response{
			Success: false,
			Error:   "Authorization header required",
			Code:    "UNAUTHORIZED",
			Time:    time.Now(),
		})
		return
	}

	// Extract token
	parts := strings.SplitN(authHeader, " ", 2)
	if len(parts) != 2 || strings.ToLower(parts[0]) != "bearer" {
		c.JSON(http.StatusUnauthorized, models.Response{
			Success: false,
			Error:   "Invalid authorization header format",
			Code:    "INVALID_TOKEN",
			Time:    time.Now(),
		})
		return
	}

	refreshToken := parts[1]

	// Validate refresh token and get session
	session, err := h.userService.GetSessionByRefreshToken(c.Request.Context(), refreshToken)
	if err != nil {
		c.JSON(http.StatusUnauthorized, models.Response{
			Success: false,
			Error:   "Invalid or expired refresh token",
			Code:    "INVALID_TOKEN",
			Time:    time.Now(),
		})
		return
	}

	// Get user
	user, err := h.userService.GetUserByID(c.Request.Context(), session.UserID)
	if err != nil {
		c.JSON(http.StatusUnauthorized, models.Response{
			Success: false,
			Error:   "User not found",
			Code:    "USER_NOT_FOUND",
			Time:    time.Now(),
		})
		return
	}

	// Generate new access token
	newAccessToken, err := h.jwtService.GenerateAccessToken(user.ID, user.Email)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to generate token",
			Code:    "TOKEN_ERROR",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: models.AuthResponse{
			Token: newAccessToken,
			User: &models.User{
				ID:        user.ID,
				Email:     user.Email,
				CreatedAt: user.CreatedAt,
			},
		},
		Time: time.Now(),
	})
}

// ForgotPassword initiates password reset
// POST /api/v1/auth/forgot-password
func (h *AuthHandler) ForgotPassword(c *gin.Context) {
	var req models.ForgotPasswordRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.Response{
			Success: false,
			Error:   "Invalid request: " + err.Error(),
			Code:    "INVALID_REQUEST",
			Time:    time.Now(),
		})
		return
	}

	// Find user
	user, err := h.userService.GetUserByEmail(c.Request.Context(), req.Email)
	if err != nil {
		// Don't reveal if user exists
		c.JSON(http.StatusOK, models.Response{
			Success: true,
			Data: gin.H{
				"message": "If the email exists, a password reset link has been sent",
			},
			Time: time.Now(),
		})
		return
	}

	// Create reset token
	resetToken, err := h.userService.CreatePasswordResetToken(c.Request.Context(), user.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to create reset token",
			Code:    "RESET_ERROR",
			Time:    time.Now(),
		})
		return
	}

	// In production, send email with reset link
	// For now, just return success (token would be sent via email)
	_ = resetToken // Would be used to construct email link

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"message": "If the email exists, a password reset link has been sent",
		},
		Time: time.Now(),
	})
}

// ResetPassword resets user password
// POST /api/v1/auth/reset-password
func (h *AuthHandler) ResetPassword(c *gin.Context) {
	var req models.ResetPasswordRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, models.Response{
			Success: false,
			Error:   "Invalid request: " + err.Error(),
			Code:    "INVALID_REQUEST",
			Time:    time.Now(),
		})
		return
	}

	// Reset password
	err := h.userService.ResetPassword(c.Request.Context(), req.Token, req.Password)
	if err != nil {
		if err == auth.ErrInvalidResetToken {
			c.JSON(http.StatusBadRequest, models.Response{
				Success: false,
				Error:   "Invalid or expired reset token",
				Code:    "INVALID_TOKEN",
				Time:    time.Now(),
			})
			return
		}
		c.JSON(http.StatusInternalServerError, models.Response{
			Success: false,
			Error:   "Failed to reset password",
			Code:    "RESET_ERROR",
			Time:    time.Now(),
		})
		return
	}

	c.JSON(http.StatusOK, models.Response{
		Success: true,
		Data: gin.H{
			"message": "Password has been reset successfully",
		},
		Time: time.Now(),
	})
}
