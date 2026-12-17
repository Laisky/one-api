import { emailField } from 'utils/email-validation';
import { showError as reportUIError } from '../../../utils/common';
import { useState, useEffect } from "react";
import PropTypes from "prop-types";
import React from "react";
import {
  Dialog,
  DialogTitle,
  DialogContent,
  DialogActions,
  OutlinedInput,
  Button,
  InputLabel,
  Grid,
  InputAdornment,
  FormControl,
  FormHelperText,
} from "@mui/material";
import { Formik } from "formik";
import { showError, showSuccess } from "utils/common";
import { useTheme } from "@mui/material/styles";
import * as Yup from "yup";
import useRegister from "hooks/useRegister";
import { API } from "utils/api";

const validationSchema = Yup.object().shape({
  email: emailField("请输入正确的邮箱地址").required("邮箱不能为空"),
  email_verification_code: Yup.string().required("验证码不能为空"),
});

const EmailModal = ({ open, handleClose, turnstileToken }) => {
  const theme = useTheme();
  const [countdown, setCountdown] = useState(30);
  const [disableButton, setDisableButton] = useState(false);
  const { sendVerificationCode } = useRegister();
  const [loading, setLoading] = useState(false);

  const submit = async (values, { setErrors, setStatus, setSubmitting }) => {
    setLoading(true);
    setSubmitting(true);
    try {
      const res = await API.post(
        `/api/oauth/email/bind?email=${encodeURIComponent(values.email)}&code=${encodeURIComponent(values.email_verification_code)}`
      );
      // The shared axios interceptor resolves to undefined on error; bail out before
      // reading res.data so a failed request can't throw and leave the bind button
      // (disabled={loading}) and Formik submit state stuck until the modal is reopened.
      if (!res) return;
      const { success, message } = res.data;
      if (success) {
        showSuccess("邮箱账户绑定成功！");
        setStatus({ success: true });
        handleClose();
      } else {
        showError(message);
        setErrors({ submit: message });
      }
    } finally {
      setLoading(false);
      setSubmitting(false);
    }
  };

  useEffect(() => {
    let countdownInterval = null;
    if (disableButton && countdown > 0) {
      countdownInterval = setInterval(() => {
        setCountdown(countdown - 1);
      }, 1000);
    } else if (countdown === 0) {
      setDisableButton(false);
      setCountdown(30);
    }
    return () => clearInterval(countdownInterval); // Clean up on unmount
  }, [disableButton, countdown]);

  const handleSendCode = async (email) => {
    try {
      setDisableButton(true);
      if (email === "") {
        showError("请输入邮箱");
        return;
      }
      if (turnstileToken === "") {
        showError("请稍后几秒重试，Turnstile 正在检查用户环境！");
        return;
      }
      setLoading(true);
      const { success, message } = await sendVerificationCode(
        email,
        turnstileToken
      );
      setLoading(false);
      if (!success) {
        showError(message);
        return;
      }
    } finally {
      setLoading(false);
    }
  };

  return (
    <Dialog open={open} onClose={handleClose}>
      <DialogTitle>绑定邮箱</DialogTitle>
      <DialogContent>
        <Grid container direction="column" alignItems="center">
          <Formik
            initialValues={{
              email: "",
              email_verification_code: "",
            }}
            enableReinitialize
            validationSchema={validationSchema}
            onSubmit={(...uiArgs) => submit(...uiArgs).catch(reportUIError)}
          >
            {({
              errors,
              touched,
              handleBlur,
              handleChange,
              handleSubmit,
              values,
            }) => (
              <form noValidate onSubmit={handleSubmit}>
                <FormControl
                  fullWidth
                  error={Boolean(touched.email && errors.email)}
                  sx={{ ...theme.typography.customInput }}
                >
                  <InputLabel htmlFor="email">Email</InputLabel>
                  <OutlinedInput
                    id="email"
                    type="text"
                    value={values.email}
                    name="email"
                    onBlur={handleBlur}
                    onChange={handleChange}
                    endAdornment={
                      <InputAdornment position="end">
                        <Button
                          variant="contained"
                          color="primary"
                          onClick={() => handleSendCode(values.email).catch(reportUIError)}
                          disabled={disableButton || loading}
                        >
                          {disableButton
                            ? `重新发送(${countdown})`
                            : "获取验证码"}
                        </Button>
                      </InputAdornment>
                    }
                    inputProps={{}}
                  />
                  {touched.email && errors.email && (
                    <FormHelperText error id="helper-email">
                      {errors.email}
                    </FormHelperText>
                  )}
                </FormControl>
                <FormControl
                  fullWidth
                  error={Boolean(
                    touched.email_verification_code &&
                      errors.email_verification_code
                  )}
                  sx={{ ...theme.typography.customInput }}
                >
                  <InputLabel htmlFor="email_verification_code">
                    验证码
                  </InputLabel>
                  <OutlinedInput
                    id="email_verification_code"
                    type="text"
                    value={values.email_verification_code}
                    name="email_verification_code"
                    onBlur={handleBlur}
                    onChange={handleChange}
                    inputProps={{}}
                  />
                  {touched.email_verification_code &&
                    errors.email_verification_code && (
                      <FormHelperText error id="helper-email_verification_code">
                        {errors.email_verification_code}
                      </FormHelperText>
                    )}
                </FormControl>
                <DialogActions>
                  <Button onClick={handleClose}>取消</Button>
                  <Button
                    disableElevation
                    disabled={loading}
                    type="submit"
                    variant="contained"
                    color="primary"
                  >
                    提交
                  </Button>
                </DialogActions>
              </form>
            )}
          </Formik>
        </Grid>
      </DialogContent>
    </Dialog>
  );
};

export default EmailModal;

EmailModal.propTypes = {
  open: PropTypes.bool,
  handleClose: PropTypes.func,
};
